package imgsrc

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/azazeal/pause"
	"github.com/moby/buildkit/client"
	gatewaypb "github.com/moby/buildkit/frontend/gateway/pb"
	"github.com/moby/buildkit/session/auth"
	"github.com/moby/buildkit/util/grpcerrors"
	"github.com/moby/buildkit/util/progress/progressui"
	dockerbuild "github.com/moby/moby/api/types/build"
	dockerclient "github.com/moby/moby/client"
	"github.com/superfly/flyctl/internal/flyerr"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func buildkitEnabled(docker *dockerclient.Client) (buildkitEnabled bool, err error) {
	ping, err := docker.Ping(context.Background(), dockerclient.PingOptions{NegotiateAPIVersion: true})
	if err != nil {
		return false, err
	}

	buildkitEnabled = ping.BuilderVersion == dockerbuild.BuilderBuildKit
	if buildkitEnv := os.Getenv("DOCKER_BUILDKIT"); buildkitEnv != "" {
		buildkitEnabled, err = strconv.ParseBool(buildkitEnv)
		if err != nil {
			return false, fmt.Errorf("DOCKER_BUILDKIT environment variable expects boolean value: %w", err)
		}
	}

	return buildkitEnabled, nil
}

func newBuildkitAuthProvider(tokenGetter func() string) *buildkitAuthProvider {
	ap := &buildkitAuthProvider{tokenGetter: tokenGetter}
	if os.Getenv("FLY_BUILD_DOCKER_AUTH") == ghcrHost {
		ap.ghcrClient = &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("unexpected GHCR token redirect")
			},
		}
	}

	return ap
}

type buildkitAuthProvider struct {
	tokenGetter           func() string
	ghcrClient            *http.Client
	flyCredentialRequests atomic.Int64
}

func (ap *buildkitAuthProvider) Register(server *grpc.Server) {
	auth.RegisterAuthServer(server, ap)
}

func (ap *buildkitAuthProvider) Credentials(ctx context.Context, req *auth.CredentialsRequest) (*auth.CredentialsResponse, error) {
	host := req.Host
	// An empty credential would let BuildKit reuse an anonymous session's
	// cached authorizer, bypassing FetchToken. Never share the Docker login.
	if ap.ghcrClient != nil && host == ghcrHost {
		return nil, status.Error(codes.Unavailable, "GHCR requires client-side token exchange")
	}
	if host == "" {
		return &auth.CredentialsResponse{}, nil
	}
	if fly := registryAuth(""); host == fly.ServerAddress || host == flyMirrorRegistry() {
		ap.flyCredentialRequests.Add(1)
		if ap.tokenGetter != nil {
			fly.Password = ap.tokenGetter()
		}
		return &auth.CredentialsResponse{Username: fly.Username, Secret: fly.Password}, nil
	}
	if host == dockerHubConfigKey {
		if hub, ok := dockerHubAuth(); ok {
			return &auth.CredentialsResponse{Username: hub.Username, Secret: hub.Password}, nil
		}
	}

	return &auth.CredentialsResponse{}, nil
}

func (ap *buildkitAuthProvider) GetTokenAuthority(ctx context.Context, req *auth.GetTokenAuthorityRequest) (*auth.GetTokenAuthorityResponse, error) {
	if ap.ghcrClient == nil || req.Host != ghcrHost {
		return nil, status.Error(codes.Unavailable, "client side tokens disabled")
	}
	// A fresh authority selects FetchToken without sharing cached tokens
	// between builds. We deliberately decline cross-session verification.
	publicKey, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, err
	}

	return &auth.GetTokenAuthorityResponse{PublicKey: publicKey}, nil
}

func (ap *buildkitAuthProvider) VerifyTokenAuthority(ctx context.Context, req *auth.VerifyTokenAuthorityRequest) (*auth.VerifyTokenAuthorityResponse, error) {
	return nil, status.Errorf(codes.Unavailable, "client side tokens disabled")
}

func newDisplay(statusCh chan *client.SolveStatus) func() error {
	return func() error {
		display, err := progressui.NewDisplay(os.Stderr, progressui.DisplayMode(os.Getenv("BUILDKIT_PROGRESS")))
		if err != nil {
			return err
		}

		// UpdateFrom must not use the incoming context.
		// Cancelling this context kills the reader of statusCh which blocks buildkit.Client's Solve() indefinitely.
		// Solve() closes statusCh at the end and UpdateFrom returns by reading the closed channel.
		//
		// See https://github.com/superfly/flyctl/pull/2682 for the context.
		_, err = display.UpdateFrom(context.Background(), statusCh)

		return err

	}
}

// Moby includes the HTTP status in the error text from DialHijack.
const h2cUpgradePrefix = "unable to upgrade to h2c, received "

// h2cUpgradeFailure is how Docker reports an org builder refusing BuildKit's
// /grpc upgrade. Builders created before their 443 service went TLS-only
// always refuse it over HTTPS.
const h2cUpgradeFailure = h2cUpgradePrefix + "500"

var errBuilderHTTPSUnsupported = errors.New("builder does not support HTTPS")

// IsBuilderHTTPSUnsupported reports whether err is an org builder refusing
// BuildKit over HTTPS. A build that fails this way never started.
func IsBuilderHTTPSUnsupported(err error) bool {
	return errors.Is(err, errBuilderHTTPSUnsupported) || (err != nil && strings.Contains(err.Error(), h2cUpgradeFailure))
}

// IsBuildFailure reports whether err is a RUN step that ran on the builder and
// exited non-zero, which building again elsewhere won't change. BuildKit sends
// the exit code back as a typed error, and the client restores the type.
// Other solve errors don't qualify: BuildKit wraps every solve failure,
// including a dropped session to flyctl, the same way. An unknown exit status
// means the process never started or its result was lost, so that doesn't
// qualify either.
func IsBuildFailure(err error) bool {
	var exitErr *gatewaypb.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode != gatewaypb.UnknownExitStatus
}

// builderLayerMissing is Docker failing to build on a cached image layer whose
// overlay2 directory is gone. A builder low on disk prunes its cache as a
// build starts, and Docker can remove a layer the build is about to use. The
// next build usually works. Some builders keep failing until they're recreated.
var builderLayerMissing = regexp.MustCompile(`failed to prepare sha256:[0-9a-f]{64} as \S+: open /data/docker/overlay2/[^/\s]+/\.tmp-committed\d+: no such file or directory$`)

func withBuilderCacheRecoveryAdvice(err error, recreatableBuilder bool) error {
	if err == nil || !recreatableBuilder || IsBuildFailure(err) {
		return err
	}

	st, ok := grpcerrors.AsGRPCStatus(err)
	if !ok {
		return err
	}

	switch msg := st.Message(); {
	case msg == "unlazy requires an applier", msg == "failed to compute cache key: unlazy requires an applier":
		return flyerr.WithSuggestion(err, "The remote builder cache is damaged. Recreating the shared builder discards its cache and can interrupt other builds. Wait for other builds to finish, then add --recreate-builder to the same fly deploy command.")
	case builderLayerMissing.MatchString(msg):
		return flyerr.WithSuggestion(err, "The remote builder lost a cached image layer this build needs. This is a builder problem, not a problem with your Dockerfile. Run the same fly deploy command again. If it fails the same way, wait for other builds to finish, then add --recreate-builder, which replaces the shared builder and discards its cache.")
	default:
		return err
	}
}

// Retry only before Docker has upgraded the connection to gRPC. Once it has,
// a disconnect can leave the outcome of a Solve RPC unknown.
func dialDockerBuildkit(ctx context.Context, docker *dockerclient.Client, appName string, password func() string) (net.Conn, error) {
	// Use Moby's cancellable upgrade with the Docker client's existing dialer,
	// which already handles the builder's proxy, TLS, or WireGuard connection.
	dial := docker.Dialer()
	upgrader, err := dockerclient.New(
		dockerclient.WithHost(docker.DaemonHost()),
		dockerclient.WithDialContext(func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dial(ctx)
		}),
		dockerclient.WithUserAgent(""),
	)
	if err != nil {
		return nil, err
	}
	defer upgrader.Close()

	delays := [...]time.Duration{100 * time.Millisecond, 250 * time.Millisecond}
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		conn, err := dialDockerBuildkitOnce(ctx, upgrader, appName, password)
		if attempt == len(delays) || (!errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF)) {
			return conn, err
		}
		pause.For(ctx, delays[attempt])
	}
}

// Keep recovery advice at the failed upgrade: classic Docker and buildpacks
// can still use an older builder's HTTP service without BuildKit RPCs.
func dialDockerBuildkitOnce(ctx context.Context, docker *dockerclient.Client, appName string, password func() string) (net.Conn, error) {
	var headers http.Header
	if password != nil {
		headers = make(http.Header)
		headers.Set("Authorization", "Basic "+basicAuth(appName, password()))
	}
	conn, err := docker.DialHijack(ctx, "/grpc", "h2c", headers)
	if err == nil {
		return conn, nil
	}

	// Moby 0.6.4 appends the daemon response or a body read error.
	// Keep the status alone so a truncated refusal isn't retried as a dial EOF.
	if status, _, ok := strings.Cut(err.Error(), ": "); ok && strings.HasPrefix(status, h2cUpgradePrefix) {
		err = errors.New(status)
	}
	if err.Error() == h2cUpgradeFailure {
		host, parseErr := url.Parse(docker.DaemonHost())
		if parseErr == nil && host.Scheme == "https" && strings.HasSuffix(host.Hostname(), ".fly.dev") {
			err = fmt.Errorf("%w; if this is an older organization builder, try WireGuard (--wg=true where supported) if it was not already tried; otherwise resolve the original WireGuard failure first. For an organization-builder deploy, add --build-only --recreate-builder to the same fly deploy command after other builds finish; this replaces the builder and discards its build cache", err)
		}
	}

	return conn, err
}
