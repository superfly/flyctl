package imgsrc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/azazeal/pause"
	"github.com/docker/docker/api/types"
	dockerclient "github.com/docker/docker/client"
	"github.com/moby/buildkit/client"
	gatewaypb "github.com/moby/buildkit/frontend/gateway/pb"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/session/auth"
	"github.com/moby/buildkit/util/grpcerrors"
	"github.com/moby/buildkit/util/progress/progressui"
	mobyclient "github.com/moby/moby/client"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/tracing"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func buildkitEnabled(docker *dockerclient.Client) (buildkitEnabled bool, err error) {
	ping, err := docker.Ping(context.Background())
	if err != nil {
		return false, err
	}

	buildkitEnabled = ping.BuilderVersion == types.BuilderBuildKit
	if buildkitEnv := os.Getenv("DOCKER_BUILDKIT"); buildkitEnv != "" {
		buildkitEnabled, err = strconv.ParseBool(buildkitEnv)
		if err != nil {
			return false, fmt.Errorf("DOCKER_BUILDKIT environment variable expects boolean value: %w", err)
		}
	}

	return buildkitEnabled, nil
}

func newBuildkitAuthProvider(tokenGetter func() string) session.Attachable {
	return &buildkitAuthProvider{
		tokenGetter: tokenGetter,
	}
}

type buildkitAuthProvider struct {
	tokenGetter func() string
}

func (ap *buildkitAuthProvider) Register(server *grpc.Server) {
	auth.RegisterAuthServer(server, ap)
}

func (ap *buildkitAuthProvider) Credentials(ctx context.Context, req *auth.CredentialsRequest) (*auth.CredentialsResponse, error) {
	token := ""
	if ap.tokenGetter != nil {
		token = ap.tokenGetter()
	}
	auths := authConfigs(token)
	res := &auth.CredentialsResponse{}
	if a, ok := auths[req.Host]; ok {
		res.Username = a.Username
		res.Secret = a.Password
	}

	return res, nil
}

func (ap *buildkitAuthProvider) FetchToken(ctx context.Context, req *auth.FetchTokenRequest) (*auth.FetchTokenResponse, error) {
	return nil, status.Errorf(codes.Unavailable, "client side tokens disabled")
}

func (ap *buildkitAuthProvider) GetTokenAuthority(ctx context.Context, req *auth.GetTokenAuthorityRequest) (*auth.GetTokenAuthorityResponse, error) {
	return nil, status.Errorf(codes.Unavailable, "client side tokens disabled")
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

// h2cUpgradeFailure is how Docker reports an org builder refusing BuildKit's
// /grpc upgrade. Builders created before their 443 service went TLS-only
// always refuse it over HTTPS. Docker returns it untyped, so match the text.
const h2cUpgradeFailure = "unable to upgrade to h2c, received 500"

// IsBuilderHTTPSUnsupported reports whether err is an org builder refusing
// BuildKit over HTTPS. A build that fails this way never started.
func IsBuilderHTTPSUnsupported(err error) bool {
	return err != nil && strings.Contains(err.Error(), h2cUpgradeFailure)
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

func withBuilderCacheRecoveryAdvice(err error, recreatableBuilder bool) error {
	if err == nil || !recreatableBuilder || IsBuildFailure(err) {
		return err
	}

	st, ok := grpcerrors.AsGRPCStatus(err)
	if !ok {
		return err
	}

	switch st.Message() {
	case "unlazy requires an applier", "failed to compute cache key: unlazy requires an applier":
		return flyerr.WithSuggestion(err, "The remote builder cache is damaged. Recreating the shared builder discards its cache and can interrupt other builds. Wait for other builds to finish, then add --recreate-builder to the same fly deploy command.")
	default:
		return err
	}
}

// Bind upgrade diagnostics to the build without inheriting its lifetime.
func dockerBuildkitDialer(buildCtx context.Context, docker *dockerclient.Client, appName string, password func() string) func(context.Context, string) (net.Conn, error) {
	parent := trace.SpanContextFromContext(buildCtx)
	attempt, _ := buildCtx.Value(dockerBuildAttemptKey{}).(trace.SpanContext)
	return func(ctx context.Context, _ string) (net.Conn, error) {
		// gRPC dials with its connection context, not the Solve context. Keep
		// its cancellation/deadline while restoring only trace correlation.
		ctx = trace.ContextWithSpanContext(ctx, parent)
		ctx = context.WithValue(ctx, dockerBuildAttemptKey{}, attempt)

		return dialDockerBuildkit(ctx, docker, appName, password)
	}
}

// Retry only before Docker has upgraded the connection to gRPC. Once it has,
// a disconnect can leave the outcome of a Solve RPC unknown.
func dialDockerBuildkit(ctx context.Context, docker *dockerclient.Client, appName string, password func() string) (conn net.Conn, retErr error) {
	ctx, span := tracing.GetTracer().Start(ctx, "docker_buildkit_upgrade")
	defer span.End()
	attempts := 0
	defer func() {
		span.SetAttributes(attribute.Int("builder.upgrade.attempts", attempts), attribute.String("builder.transport", dockerBuildTransport(docker.DaemonHost())))
		recordDockerBuildResult(ctx, span, "buildkit_upgrade", retErr, false)
	}()
	// Use Moby's cancellable upgrade with the Docker client's existing dialer,
	// which already handles the builder's proxy, TLS, or WireGuard connection.
	dial := docker.Dialer()
	upgrader, err := mobyclient.New(
		mobyclient.WithHost(docker.DaemonHost()),
		mobyclient.WithDialContext(func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dial(ctx)
		}),
		mobyclient.WithUserAgent(""),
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
		attempts++
		conn, err := dialDockerBuildkitOnce(ctx, upgrader, appName, password)
		if attempt == len(delays) || (!errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF)) {
			return conn, err
		}
		pause.For(ctx, delays[attempt])
	}
}

// Keep recovery advice at the failed upgrade: classic Docker and buildpacks
// can still use an older builder's HTTP service without BuildKit RPCs.
func dialDockerBuildkitOnce(ctx context.Context, docker *mobyclient.Client, appName string, password func() string) (net.Conn, error) {
	var headers http.Header
	if password != nil {
		headers = make(http.Header)
		headers.Set("Authorization", "Basic "+basicAuth(appName, password()))
	}
	conn, err := docker.DialHijack(ctx, "/grpc", "h2c", headers)
	if err != nil && err.Error() == h2cUpgradeFailure {
		host, parseErr := url.Parse(docker.DaemonHost())
		if parseErr == nil && host.Scheme == "https" && strings.HasSuffix(host.Hostname(), ".fly.dev") {
			err = fmt.Errorf("%w; if this is an older organization builder, try WireGuard (--wg=true where supported) if it was not already tried; otherwise resolve the original WireGuard failure first. For an organization-builder deploy, add --build-only --recreate-builder to the same fly deploy command after other builds finish; this replaces the builder and discards its build cache", err)
		}
	}

	return conn, err
}
