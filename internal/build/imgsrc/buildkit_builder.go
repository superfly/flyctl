package imgsrc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/containerd/containerd/api/services/content/v1"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/moby/buildkit/client"
	"github.com/opencontainers/go-digest"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/helpers"
	"github.com/superfly/flyctl/internal/cmdfmt"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/requestauth"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/terminal"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var _ imageBuilder = (*BuildkitBuilder)(nil)

type BuildkitBuilder struct {
	// addr is the address of the Buildkit daemon.
	// The client may need a WireGuard connection to reach the address.
	addr                 string
	connectOverWireguard bool

	// provisioner is used to provision a builder machine if needed.
	provisioner *Provisioner
	replacement *BuilderReplacement
}

// NewBuildkitBuilder creates a builder that directly uses Buildkit instead of Docker Engine.
// addr is the address of the deamon (e.g. "foobar.flycast:1234" which is optional).
func NewBuildkitBuilder(addr string, provisioner *Provisioner, connectOverWireguard bool, replacement *BuilderReplacement) *BuildkitBuilder {
	if !provisioner.UseBuildkit() {
		panic("provisioner must be configured to use Buildkit")
	}

	return &BuildkitBuilder{addr: addr, provisioner: provisioner, connectOverWireguard: connectOverWireguard, replacement: replacement}
}

func (r *BuildkitBuilder) Name() string { return "Buildkit" }

func (*BuildkitBuilder) usesDockerfile() {}

func (r *BuildkitBuilder) Run(ctx context.Context, _ *dockerClientFactory, streams *iostreams.IOStreams, opts ImageOptions, build *build) (*DeploymentImage, string, error) {
	ctx, span := tracing.GetTracer().Start(ctx, "buildkit_builder", trace.WithAttributes(opts.ToSpanAttributes()...))
	defer span.End()

	build.BuildStart()
	defer build.BuildFinish()

	var dockerfile string

	switch {
	case opts.DockerfilePath != "" && !helpers.FileExists(opts.DockerfilePath):
		return nil, "", fmt.Errorf("dockerfile '%s' not found", opts.DockerfilePath)
	case opts.DockerfilePath != "":
		dockerfile = opts.DockerfilePath
	default:
		dockerfile = ResolveDockerfile(opts.WorkingDir)
	}

	if dockerfile == "" {
		terminal.Debug("dockerfile not found, skipping")

		return nil, "", nil
	}

	build.ImageBuildStart()
	defer build.ImageBuildFinish()

	image, err := r.buildWithBuildkit(ctx, streams, opts, dockerfile, build)
	if err != nil {
		return nil, "", err
	}
	build.BuilderMeta.RemoteMachineId = image.BuilderID
	cmdfmt.PrintDone(streams.ErrOut, "Building image done")
	span.SetAttributes(image.ToSpanAttributes()...)

	return image, "", nil
}

func (r *BuildkitBuilder) buildWithBuildkit(ctx context.Context, streams *iostreams.IOStreams, opts ImageOptions, dockerfilePath string, buildState *build) (i *DeploymentImage, err error) {
	ctx, span := tracing.GetTracer().Start(ctx, "buildkit_build", trace.WithAttributes(opts.ToSpanAttributes()...))
	defer func() {
		if err != nil {
			tracing.RecordErrorEvent(ctx, span, err)
		}
		streams.StopProgressIndicator()
		span.End()
	}()

	var app *flaps.App
	if r.connectOverWireguard {
		app, err = r.provisioner.GetRemoteBuilderApp(ctx)
		if err != nil {
			return nil, err
		}
		if r.addr == "" && app != nil {
			r.addr = fmt.Sprintf("%s.flycast:%d", app.Name, buildkitGRPCPort)
		}
	} else if r.addr == "" {
		if flag.GetBuildkitImage(ctx) != "" {
			return nil, fmt.Errorf("the private BuildKit builder requires WireGuard; omit --buildkit and --buildkit-image and unset BUILDKIT_IMAGE to use the HTTPS remote builder with --wg=false")
		}
		return nil, fmt.Errorf("the private BuildKit builder requires WireGuard; omit --buildkit to use the HTTPS remote builder with --wg=false")
	} else if r.replacement != nil {
		return nil, fmt.Errorf("--recreate-builder requires WireGuard for the private BuildKit builder; omit --recreate-builder to connect directly to the configured BuildKit endpoint")
	}

	buildState.BuilderInitStart()
	defer buildState.BuilderInitFinish()
	buildState.SetBuilderMetaPart1("buildkit", r.addr, "")

	streams.StartProgressIndicator()

	buildkitClient, err := r.connectClient(ctx, app, opts.AppName, buildkitConnectTimeout)
	if err != nil {
		return nil, fmt.Errorf("failed to create buildkit client: %w", err)
	}

	streams.StopProgressIndicator()
	cmdfmt.PrintDone(streams.ErrOut, fmt.Sprintf("Connected to buildkit daemon at %s", r.addr))

	buildState.BuildAndPushStart()
	defer buildState.BuildAndPushFinish()

	res, err := buildImage(ctx, buildkitClient, opts, dockerfilePath)
	if err != nil {
		return nil, err
	}

	image, err := newDeploymentImage(ctx, buildkitClient, res, opts.Tag, "", opts.Publish)
	if err != nil {
		return nil, err
	}
	image.BuilderID, err = workerHostname(ctx, buildkitClient)
	if err != nil {
		return nil, err
	}

	return image, nil
}

const buildkitConnectTimeout = 90 * time.Second

// A stopped shared builder may have accepted the connection through
// Flycast. Retain the existing start path without replacing its cache.
func (r *BuildkitBuilder) wakeStoppedBuilder(ctx context.Context, app *flaps.App) error {
	ctx = requestauth.WithOrganizations(ctx, r.provisioner.orgID)
	machine, err := r.provisioner.validateBuilder(ctx, app)
	if !errors.Is(err, BuilderMachineNotStarted) {
		// An inconclusive check still permits the read-only reconnect.
		return nil
	}
	switch machine.State {
	case fly.MachineStateStopped, fly.MachineStateSuspended:
		return startOrRestartBuilderMachine(ctx, app.Name, machine)
	}

	return nil
}

func (r *BuildkitBuilder) connectClient(ctx context.Context, app *flaps.App, appName string, budget time.Duration) (*client.Client, error) {
	ensureBuilder := false
	var err error
	if r.addr == "" || r.replacement != nil {
		updateProgress(ctx, "Updating remote builder...")
		_, app, err = r.provisioner.EnsureBuilder(
			ctx, os.Getenv("FLY_REMOTE_BUILDER_REGION"), r.replacement,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to ensure BuildKit builder: %w", err)
		}
		r.addr = fmt.Sprintf("%s.flycast:%d", app.Name, buildkitGRPCPort)
		ensureBuilder = true
	}
	// Share one budget across agent startup, tunnel probing and Info,
	// including a change of route. Provisioning and the build itself
	// keep the caller's deadline.
	caller := ctx
	ctx, cancel := context.WithTimeoutCause(ctx, budget, fmt.Errorf("connecting to BuildKit: %w", context.DeadlineExceeded))
	defer cancel()
	ctx, span := tracing.GetTracer().Start(ctx, "buildkit.connect")
	defer span.End()
	var opts []client.ClientOpt
	if app != nil {
		apiClient := flyutil.ClientFromContext(ctx)
		_, dialer, err := agent.BringUpAgentOrgSlug(ctx, apiClient, app.Organization.Slug, app.Network, true)
		if err != nil {
			return nil, fmt.Errorf("failed wireguard connection: %w", err)
		}
		opts = append(opts, client.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
			// The agent acknowledges a connection only after its upstream dial.
			span.AddEvent("buildkit.dial.start")
			conn, err := dialer.DialContext(ctx, "tcp", addr)
			span.AddEvent("buildkit.dial.finish", trace.WithAttributes(attribute.Bool("success", err == nil)))
			if err != nil {
				return nil, err
			}

			return &buildkitConn{Conn: conn, span: span}, nil
		}))
	}

	updateProgress(ctx, "Connecting to buildkit daemon at %s...", r.addr)
	// A direct probe with a WireGuard fallback still needs to try that route.
	retry := app != nil || !r.connectOverWireguard
	var beforeRetry func() error
	if !ensureBuilder && app != nil && app.AppRole == appRoleRemoteBuilder && r.provisioner.buildkitImage != "" && r.addr == fmt.Sprintf("%s.flycast:%d", app.Name, buildkitGRPCPort) {
		beforeRetry = func() error { return r.wakeStoppedBuilder(ctx, app) }
	}
	buildkitClient, fallback, err := probeBuildkit(ctx, r.addr, 25*time.Second, retry, beforeRetry, opts...)
	if err != nil {
		if !fallback || ctx.Err() != nil {
			return nil, fmt.Errorf("failed to connect to buildkit: %w", err)
		}
		if !r.connectOverWireguard {
			return nil, fmt.Errorf("failed to connect to buildkit at %s: %w", r.addr, err)
		}
		if app == nil { // Retry with Wireguard connection
			flapsClient := flapsutil.ClientFromContext(ctx)
			app, err = flapsClient.GetApp(ctx, appName)
			if err != nil {
				return nil, fmt.Errorf("failed to get app: %w", err)
			}

			deadline, _ := ctx.Deadline()

			return r.connectClient(caller, app, appName, time.Until(deadline))
		} else if !ensureBuilder && r.provisioner.buildkitImage != "" { // Retry with ensureBuilder
			r.addr = ""

			// A different builder gets its own connection budget after provisioning.
			return r.connectClient(caller, nil, appName, buildkitConnectTimeout)
		} else {
			return nil, fmt.Errorf("failed to connect to buildkit: %w", err)
		}
	}

	return buildkitClient, nil
}

// Record the first response separately from the agent's dial acknowledgment.
type buildkitConn struct {
	net.Conn
	span  trace.Span
	first sync.Once
}

func (c *buildkitConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.first.Do(func() { c.span.AddEvent("buildkit.first_byte") })
	}
	return n, err
}

// Only Info is replayable. A failed reconnect must not trigger provisioning
// or discard the existing builder. The bool permits the legacy route fallback.
func probeBuildkit(ctx context.Context, addr string, timeout time.Duration, retry bool, beforeRetry func() error, opts ...client.ClientOpt) (*client.Client, bool, error) {
	span := trace.SpanFromContext(ctx)
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		c, err := client.New(buildkitTracingContext(ctx), addr, opts...)
		if err != nil {
			return nil, false, fmt.Errorf("failed to create buildkit client: %w", err)
		}
		read, cancel := context.WithTimeout(ctx, timeout)
		span.AddEvent("buildkit.info.start", trace.WithAttributes(attribute.Int("attempt", attempt)))
		_, err = c.Info(read)
		stalled := read.Err() == context.DeadlineExceeded && status.Code(err) == codes.DeadlineExceeded
		cancel()
		span.AddEvent("buildkit.info.finish", trace.WithAttributes(attribute.Bool("success", err == nil)))
		if err == nil {
			return c, false, nil
		}
		_ = c.Close()
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		code := status.Code(err)
		if code == codes.Unauthenticated || code == codes.PermissionDenied {
			return nil, false, err
		}
		// A gRPC dial can reach its own deadline before Info does.
		dialTimeout := code == codes.Unavailable && strings.Contains(err.Error(), "Error while dialing:") &&
			(strings.Contains(err.Error(), "context deadline exceeded") || strings.Contains(err.Error(), "i/o timeout"))
		preface := code == codes.Unavailable && strings.Contains(err.Error(), "error reading server preface")
		if !retry || attempt > 1 || (!preface && !stalled && !dialTimeout) {
			return nil, attempt == 1, err
		}
		if beforeRetry != nil {
			if err := beforeRetry(); err != nil {
				return nil, false, fmt.Errorf("starting existing builder: %w", err)
			}
		}
	}
}

func updateProgress(ctx context.Context, msg string, a ...any) {
	msg = fmt.Sprintf(msg+"\n", a...)
	streams := iostreams.FromContext(ctx)
	if streams.IsInteractive() {
		streams.ChangeProgressIndicatorMsg(msg)
	} else {
		fmt.Fprintln(streams.ErrOut, msg)
	}
}

func readContent(ctx context.Context, contentClient content.ContentClient, desc *Descriptor) (string, error) {
	readClient, err := contentClient.Read(ctx, &content.ReadContentRequest{Digest: desc.Digest})
	if err != nil {
		return "", fmt.Errorf("failed to create read stream: %w", err)
	}
	var data []byte
	for {
		resp, err := readClient.Recv()
		if err != nil {
			if err == io.EOF {
				break
			}

			return "", fmt.Errorf("failed to read from stream: %w", err)
		}
		data = append(data, resp.Data...)
	}

	return string(data), nil
}

func readPushedBuildkitManifest(ctx context.Context, tag, manifestDigest string) (string, error) {
	expected, err := digest.Parse(manifestDigest)
	if err != nil || expected.Algorithm() != digest.SHA256 {
		return "", fmt.Errorf("BuildKit did not return a sha256 manifest digest")
	}
	ref, err := name.NewTag(tag, name.StrictValidation)
	if err != nil {
		return "", err
	}
	creds := registryAuth(config.Tokens(ctx).Docker())
	if ref.RegistryStr() != creds.ServerAddress {
		return "", fmt.Errorf("registry differs from configured Fly registry")
	}
	const manifestWait = 5 * time.Second
	ctx, cancel := context.WithTimeout(ctx, manifestWait)
	defer cancel()
	manifestRef := ref.Context().Digest(expected.String())
	wait := imageWait{timeout: manifestWait, delay: time.Second, max: 2 * time.Second}
	// Let the context-aware visibility wait own retries.
	opts := []remote.Option{
		remote.WithContext(ctx),
		remote.WithAuth(&authn.Basic{Username: creds.Username, Password: creds.Password}),
		remote.WithRetryStatusCodes(),
		remote.WithRetryPredicate(func(error) bool { return false }),
	}
	manifest, err := waitForImage(ctx, "Pushed manifest is not visible yet", wait, io.Discard, func() (*remote.Descriptor, error, bool) {
		desc, err := remote.Get(manifestRef, opts...)
		var registryErr *transport.Error

		return desc, err, errors.As(err, &registryErr) && registryErr.StatusCode == http.StatusNotFound
	})
	if err != nil {
		return "", err
	}
	if digest.FromBytes(manifest.Manifest) != expected {
		return "", fmt.Errorf("registry manifest differs from BuildKit digest")
	}

	return string(manifest.Manifest), nil
}
