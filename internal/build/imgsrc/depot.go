package imgsrc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	depotbuild "github.com/depot/depot-go/build"
	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/session/secrets/secretsprovider"
	"github.com/moby/buildkit/util/grpcerrors"
	"github.com/moby/buildkit/worker/label"
	"github.com/pkg/errors"
	"github.com/superfly/flyctl/helpers"
	"github.com/superfly/flyctl/internal/cmdfmt"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/metrics"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/terminal"
	"github.com/tonistiigi/fsutil"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var _ imageBuilder = (*DepotBuilder)(nil)

const depotProvisionTimeout = 5 * time.Minute

type depotBuilderScope int

const (
	DepotBuilderScopeOrganization depotBuilderScope = iota
	DepotBuilderScopeApp
)

func (s depotBuilderScope) String() string {
	switch s {
	case DepotBuilderScopeOrganization:
		return "organization"
	case DepotBuilderScopeApp:
		return "app"
	default:
		return "unknown"
	}
}

type DepotBuilder struct {
	Scope depotBuilderScope
}

func (d *DepotBuilder) Name() string { return "depot.dev" }

func (*DepotBuilder) usesDockerfile() {}

func (d *DepotBuilder) Run(ctx context.Context, _ *dockerClientFactory, streams *iostreams.IOStreams, opts ImageOptions, build *build) (*DeploymentImage, string, error) {
	ctx, span := tracing.GetTracer().Start(ctx, "depot_builder", trace.WithAttributes(opts.ToSpanAttributes()...))
	defer span.End()

	build.BuildStart()

	var dockerfile string

	switch {
	case opts.DockerfilePath != "" && !helpers.FileExists(opts.DockerfilePath):
		build.BuildFinish()
		err := fmt.Errorf("dockerfile '%s' not found", opts.DockerfilePath)
		tracing.RecordError(ctx, span, err, "failed to find dockerfile")

		return nil, "", err
	case opts.DockerfilePath != "":
		dockerfile = opts.DockerfilePath
	default:
		dockerfile = ResolveDockerfile(opts.WorkingDir)
	}

	if dockerfile == "" {
		span.AddEvent("dockerfile not found, skipping")
		terminal.Debug("dockerfile not found, skipping")
		build.BuildFinish()

		return nil, "", nil
	}

	var relDockerfile string
	if isPathInRoot(dockerfile, opts.WorkingDir) {
		// pass the relative path to Dockerfile within the context
		p, err := filepath.Rel(opts.WorkingDir, dockerfile)
		if err != nil {
			tracing.RecordError(ctx, span, err, "failed to get relative dockerfile path")
			build.BuildFinish()

			return nil, "", err
		}
		// On Windows, convert \ to a slash / as the docker build will
		// run in a Linux VM at the end.
		relDockerfile = filepath.ToSlash(p)
	}
	span.SetAttributes(attribute.String("relative_dockerfile_path", relDockerfile))

	build.ImageBuildStart()

	image, err := depotBuild(ctx, streams, opts, dockerfile, build, d.Scope, depotProvisionTimeout)
	if err != nil {
		metrics.SendNoData(ctx, "remote_builder_failure")
		build.ImageBuildFinish()
		build.BuildFinish()
		tracing.RecordError(ctx, span, err, "failed to build image")

		return nil, "", errors.Wrap(err, "error building")
	}
	build.BuilderMeta.RemoteMachineId = image.BuilderID
	build.ImageBuildFinish()
	build.BuildFinish()
	cmdfmt.PrintDone(streams.ErrOut, "Building image done")

	span.SetAttributes(image.ToSpanAttributes()...)

	return image, "", nil
}

func depotBuild(ctx context.Context, streams *iostreams.IOStreams, opts ImageOptions, dockerfilePath string, buildState *build, scope depotBuilderScope, provisionTimeout time.Duration) (*DeploymentImage, error) {
	return depotBuildWithAttempt(ctx, streams, opts, dockerfilePath, buildState, scope, provisionTimeout, depotBuildAttempt)
}

type depotBuildAttemptFunc func(context.Context, *iostreams.IOStreams, ImageOptions, string, *build, depotBuilderScope, time.Duration) (*DeploymentImage, bool, error)

type depotFallbackError struct {
	err error
}

func (e *depotFallbackError) Error() string { return e.err.Error() }
func (e *depotFallbackError) Unwrap() error { return e.err }

func isDepotFallbackError(err error) bool {
	var fallbackErr *depotFallbackError

	return errors.As(err, &fallbackErr)
}

// Only a direct ListWorkers failure can carry this marker. The assigned
// target identifies the route requested, not the peer that answered.
type depotCertificateError struct {
	error
	buildID, target string
}

func (e *depotCertificateError) Unwrap() error { return e.error }

func repeatedDepotCertificateError(first, second error) bool {
	var a, b *depotCertificateError
	return errors.As(first, &a) && errors.As(second, &b) &&
		a.buildID != b.buildID && a.target == b.target
}

func isDepotAcquisitionDNSNotFound(err error) bool {
	var dnsErr *net.DNSError
	return connect.CodeOf(err) == connect.CodeUnavailable && errors.As(err, &dnsErr) &&
		dnsErr.IsNotFound && !dnsErr.IsTimeout && dnsErr.Name == "api.depot.dev"
}

func depotBuildWithAttempt(ctx context.Context, streams *iostreams.IOStreams, opts ImageOptions, dockerfilePath string, buildState *build, scope depotBuilderScope, provisionTimeout time.Duration, attempt depotBuildAttemptFunc) (*DeploymentImage, error) {
	if opts.DepotProgress == nil {
		opts.DepotProgress = new(DepotProgress)
	}
	image, retryable, err := attempt(ctx, streams, opts, dockerfilePath, buildState, scope, provisionTimeout)
	retrying := retryable && !contextEnded(ctx)
	recordDepotAttempt(ctx, 1, buildState.BuilderMeta.DepotConnectionStage, err, retryable, retrying)
	if !retrying {
		return image, err
	}
	firstStage := buildState.BuilderMeta.DepotConnectionStage
	firstErr := err

	fmt.Fprintln(streams.ErrOut, "Retrying the image build once with a fresh Depot build...")
	image, retryable, err = attempt(ctx, streams, opts, dockerfilePath, buildState, scope, provisionTimeout)
	recordDepotAttempt(ctx, 2, buildState.BuilderMeta.DepotConnectionStage, err, retryable, false)
	// Once a worker reached readiness the first attempt may have run customer build steps.
	firstCode := connect.CodeOf(firstErr)
	firstAuthRefusal := firstCode == connect.CodeUnauthenticated || firstCode == connect.CodePermissionDenied
	// An acquisition timeout on the retry doesn't confirm a certificate failure.
	firstCertificate := firstStage == "tls_handshake" && isDepotUnknownAuthorityHandshake(firstErr)
	acquireDeadline := firstStage != "ready" && !firstAuthRefusal && !firstCertificate && errors.Is(err, errDepotWorkerDeadline)
	bothHandshakes := firstStage == "tls_handshake" && buildState.BuilderMeta.DepotConnectionStage == "tls_handshake"
	repeatedEOF := isDepotTLSHandshakeEOF(firstErr) && isDepotTLSHandshakeEOF(err)
	repeatedReset := isDepotTLSResetTimeout(firstErr) && isDepotTLSResetTimeout(err)
	repeatedDeadline := isDepotTLSHandshakeDeadline(firstErr) && isDepotTLSHandshakeDeadline(err)
	// An org Docker builder can't guarantee app-scoped caching or BuildKit secrets.
	repeatedCertificate := scope == DepotBuilderScopeOrganization && len(opts.BuildSecrets) == 0 &&
		repeatedDepotCertificateError(firstErr, err)
	repeatedDNSNotFound := firstStage == "acquire" && buildState.BuilderMeta.DepotConnectionStage == "acquire" &&
		isDepotAcquisitionDNSNotFound(firstErr) && isDepotAcquisitionDNSNotFound(err)
	if acquireDeadline || repeatedDNSNotFound || (bothHandshakes && (repeatedEOF || repeatedReset || repeatedDeadline || repeatedCertificate)) {
		err = &depotFallbackError{err: err}
	}

	return image, err
}

func depotBuildAttempt(ctx context.Context, streams *iostreams.IOStreams, opts ImageOptions, dockerfilePath string, buildState *build, scope depotBuilderScope, provisionTimeout time.Duration) (image *DeploymentImage, retryable bool, retErr error) {
	ctx, span := tracing.GetTracer().Start(ctx, "depot_build", trace.WithAttributes(opts.ToSpanAttributes()...))
	defer func() {
		if retErr != nil {
			tracing.RecordErrorEvent(ctx, span, retErr)
		}
		span.End()
	}()

	buildState.BuilderInitStart()
	buildState.SetBuilderMetaPart1(depotBuilderType, "", "")
	buildState.BuilderMeta.DepotAcquisitionTarget = ""

	// The provisioning deadline covers setup. The image build uses the parent context.
	provisionCtx, cancel := context.WithTimeoutCause(ctx, provisionTimeout, fmt.Errorf("provisioning Depot builder: %w", context.DeadlineExceeded))
	defer cancel()

	// The SDK captures the context for Finish when it opens the build record.
	// Start its cleanup budget at the end of this attempt, after a potentially long solve.
	finishCtx, cancelFinish := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelFinish()
	stage, stop := opts.DepotProgress.start(provisionCtx, streams)
	buildkit, build, buildErr := initBuilder(provisionCtx, finishCtx, buildState, opts.AppName, stage, scope)
	if build != nil {
		if build.ID != "" {
			span.SetAttributes(attribute.String("depot.build.id", build.ID))
		}
		defer func() {
			timer := time.AfterFunc(10*time.Second, cancelFinish)
			defer timer.Stop()
			build.Finish(buildErr)
		}()
	}
	if buildErr != nil {
		stop()
		tracing.RecordCancellation(provisionCtx, span)
		return nil, true, buildErr
	}
	defer buildkit.release()

	recordDepotAcquisition(buildState.BuilderMeta, buildkit.machine.ServerName)
	if workerID := buildState.BuilderMeta.DepotAcquisitionTarget; workerID != "" {
		span.SetAttributes(attribute.String("depot.worker.id", workerID))
	}

	span.AddEvent("connecting to buildkit")
	var buildkitClient *client.Client
	var hostname string
	stage("Connecting to the Depot worker...")
	buildkitClient, hostname, buildErr = buildkit.connect(provisionCtx, buildState.BuilderMeta)
	stop()
	if buildErr != nil {
		tracing.RecordCancellation(provisionCtx, span)
		err := errors.Wrap(buildErr, "connecting to Depot builder")
		target := buildState.BuilderMeta.DepotAcquisitionTarget
		if build.ID != "" && target != "" && !contextEnded(provisionCtx) && buildkit.directUnknownAuthority(buildErr) {
			err = &depotCertificateError{error: err, buildID: build.ID, target: target}
		}

		return nil, !errors.Is(buildErr, errDepotProxyForbidden), err
	}

	tb := render.NewTextBlock(ctx, "Building image with Depot")
	link := streams.CreateLink("build: ", build.BuildURL)
	tb.Done(link)

	buildState.BuildAndPushStart()
	res, retryable, buildErr := buildDepotImage(ctx, buildkitClient, opts, dockerfilePath)
	buildState.BuildAndPushFinish()
	if buildErr != nil {
		return nil, retryable, buildErr
	}

	link = streams.CreateLink("Build Summary: ", build.BuildURL)
	tb.Done(link)

	image, err := newDeploymentImage(ctx, buildkitClient, res, opts.Tag, hostname, false)

	return image, false, err
}

func (w *depotWorker) directUnknownAuthority(err error) bool {
	// Every earlier attempt must have reached ListWorkers and failed with
	// the exact startup EOF. Exclude configured proxies even after NO_PROXY.
	if w.attempts != w.startupEOFs+1 || w.client == nil || w.machine.Cert == "" ||
		w.proxy != nil || os.Getenv("HTTPS_PROXY") != "" || os.Getenv("https_proxy") != "" {
		return false
	}
	st, ok := grpcerrors.AsGRPCStatus(err)

	return ok && st.Code() == codes.Unavailable &&
		st.Message() == `connection error: desc = "transport: authentication handshake failed: tls: failed to verify certificate: x509: certificate signed by unknown authority"`
}

func isDepotConnectionLoss(err error) bool {
	st, ok := grpcerrors.AsGRPCStatus(err)
	if !ok {
		return false
	}

	if st.Code() == codes.Unavailable {
		return isDepotStatusConnectionLoss(st.Message())
	}
	if st.Code() != codes.Canceled {
		return false
	}

	switch st.Message() {
	case "grpc: the client connection is closing",
		"rpc error: code = Canceled desc = grpc: the client connection is closing":
		return true
	default:
		return strings.HasSuffix(st.Message(), ": Canceled: grpc: the client connection is closing")
	}
}

func isDepotStatusConnectionLoss(message string) bool {
	if message == "error reading from server: EOF" {
		return true
	}
	if !strings.HasPrefix(message, "error reading from server: read tcp ") {
		return false
	}

	for _, suffix := range []string{
		": read: operation timed out",
		": read: connection timed out",
		": read: connection reset by peer",
		": wsarecv: An existing connection was forcibly closed by the remote host.",
		": wsarecv: A connection attempt failed because the connected party did not properly respond after a period of time, or established connection failed because connected host has failed to respond.",
	} {
		if strings.HasSuffix(message, suffix) {
			return true
		}
	}

	return false
}

var depotMachineID = regexp.MustCompile(`^[0-9a-f]{14}$`)

// The acquired routing target is not proof of a successful connection. Retain
// only the observed Fly Machine ID format, not arbitrary routing data.
func recordDepotAcquisition(meta *uiex.BuilderMeta, serverName string) {
	if depotMachineID.MatchString(serverName) {
		meta.DepotAcquisitionTarget = serverName
	}
}

// initBuilder acquires a Depot machine using a new build record.
// The caller must finish the build record even if acquiring the machine fails.
func initBuilder(ctx, finishCtx context.Context, buildState *build, appName string, stage func(string), builderScope depotBuilderScope) (m *depotWorker, b *depotbuild.Build, retErr error) {
	ctx, span := tracing.GetTracer().Start(ctx, "init_depot_build")
	buildState.BuilderMeta.DepotConnectionStage = "ensure_builder"

	defer func() {
		if retErr != nil {
			tracing.RecordErrorEvent(ctx, span, retErr)
			buildState.BuilderMeta.DepotConnectionOutcome = depotConnectOutcome(ctx, retErr)
		}
		buildState.BuilderInitFinish()
		span.End()
	}()

	uiexClient := uiexutil.ClientFromContext(ctx)
	region := os.Getenv("FLY_REMOTE_BUILDER_REGION")
	if region != "" {
		region = "fly-" + region
	}
	span.SetAttributes(attribute.String("depot_builder_region", region))

	// Scope HTTP milestones to provisioning, before the worker RPC.
	requestCtx, finishRequest := observeBuilderHTTP(ctx, span)
	buildInfo, err := uiexClient.EnsureDepotBuilder(requestCtx, uiex.EnsureDepotBuilderRequest{
		AppName:      &appName,
		Region:       &region,
		BuilderScope: new(builderScope.String()),
	})
	finishRequest(err)
	if err != nil {
		return nil, nil, err
	}

	build, err := depotbuild.FromExistingBuild(finishCtx, *buildInfo.BuildId, *buildInfo.BuildToken)
	if err != nil {
		return nil, nil, err
	}

	span.AddEvent("Acquiring Depot machine")
	buildState.BuilderMeta.DepotConnectionStage = "acquire"

	stage("Waiting for a Depot worker...")
	machine, err := acquireDepotWorker(ctx, build.ID, build.Token)

	return machine, &build, err
}

func buildImage(ctx context.Context, buildkitClient *client.Client, opts ImageOptions, dockerfilePath string) (*client.SolveResponse, error) {
	ctx, span := tracing.GetTracer().Start(ctx, "depot_build_image", trace.WithAttributes(opts.ToSpanAttributes()...))
	defer span.End()
	res, err := buildImageOnce(ctx, buildkitClient, opts, dockerfilePath, opts.Compression, opts.Publish, nil)
	if err != nil {
		tracing.RecordErrorEvent(ctx, span, err)
	}

	return res, err
}

func buildDepotImage(ctx context.Context, buildkitClient *client.Client, opts ImageOptions, dockerfilePath string) (*client.SolveResponse, bool, error) {
	ctx, span := tracing.GetTracer().Start(ctx, "depot_build_image", trace.WithAttributes(opts.ToSpanAttributes()...))
	defer span.End()
	var solve depotSolve
	res, retried, err := solveImageWithCompressionFallback(ctx, opts, func(compression string, publish bool) (*client.SolveResponse, error) {
		return buildImageOnce(ctx, buildkitClient, opts, dockerfilePath, compression, publish, &solve)
	})
	if retried {
		span.AddEvent("retried after decoding compression blobs")
	}
	if err != nil {
		tracing.RecordErrorEvent(ctx, span, err)

		return nil, solve.retryable(err, retried), err
	}

	return res, false, nil
}

func buildImageOnce(ctx context.Context, buildkitClient *client.Client, opts ImageOptions, dockerfilePath, compression string, publish bool, depot *depotSolve) (*client.SolveResponse, error) {
	var (
		res *client.SolveResponse
		err error
	)
	exportEntry := imageExportEntry(opts, compression, publish)

	dockerfileDir, err := fsutil.NewFS(filepath.Dir(dockerfilePath))
	if err != nil {
		return nil, err
	}
	contextDir, err := fsutil.NewFS(opts.WorkingDir)
	if err != nil {
		return nil, err
	}

	ch := make(chan *client.SolveStatus)
	displayDone := make(chan struct{})
	buildCtx := ctx
	eg, ctx := errgroup.WithContext(ctx)
	eg.Go(func() error {
		solverOptions := client.SolveOpt{
			Frontend: "dockerfile.v0",
			FrontendAttrs: map[string]string{
				"filename": filepath.Base(dockerfilePath),
				"target":   opts.Target,
				"platform": "linux/amd64",
			},
			LocalMounts: map[string]fsutil.FS{
				"dockerfile": dockerfileDir,
				"context":    contextDir,
			},
			Exports: []client.ExportEntry{exportEntry},
			// Prevent recording the build steps and traces in buildkit as it is _very_ slow.
			Internal: true,
		}
		if opts.NoCache {
			solverOptions.FrontendAttrs["no-cache"] = ""
		}
		for k, v := range opts.Label {
			solverOptions.FrontendAttrs["label:"+k] = v
		}
		for k, v := range opts.BuildArgs {
			solverOptions.FrontendAttrs["build-arg:"+k] = v
		}

		secrets := make(map[string][]byte)
		for k, v := range opts.BuildSecrets {
			secrets[k] = []byte(v)
		}
		auth := newBuildkitAuthProvider(func() string {
			return config.Tokens(ctx).Docker()
		})
		solverOptions.Session = append(
			solverOptions.Session,
			auth,
			secretsprovider.FromMap(secrets),
		)

		solveCtx := withSolveContexts(ctx, buildCtx)
		if depot != nil {
			res, err = depot.run(solveCtx, buildkitClient, solverOptions, ch, displayDone)
		} else {
			res, err = buildkitClient.Solve(solveCtx, nil, solverOptions, ch)
		}
		if publish {
			recordBuildkitPushAuth(trace.SpanFromContext(ctx), opts.Tag, auth.flyCredentialRequests.Load(), err)
		}

		return err
	})
	eg.Go(func() error {
		defer close(displayDone)
		return newDisplay(ch)()
	})

	if err := eg.Wait(); err != nil {
		return nil, err
	}

	return res, nil
}

func imageExportEntry(opts ImageOptions, compression string, publish bool) client.ExportEntry {
	exportEntry := client.ExportEntry{
		Type: "image",
		Attrs: map[string]string{
			"name":           opts.Tag,
			"oci-mediatypes": "true",
		},
	}

	if publish {
		exportEntry.Attrs["push"] = "true"
	}

	exportEntry.Attrs["compression"] = compression
	exportEntry.Attrs["compression-level"] = strconv.Itoa(opts.CompressionLevel)
	exportEntry.Attrs["force-compression"] = "true"

	return exportEntry
}

func solveImageWithCompressionFallback(ctx context.Context, opts ImageOptions, solve func(string, bool) (*client.SolveResponse, error)) (*client.SolveResponse, bool, error) {
	res, err := solve(opts.Compression, opts.Publish)
	// Recovery requires three solves. Replaying uncached build steps could change
	// their output or repeat external side effects, so preserve --no-cache semantics.
	if err == nil || opts.NoCache || opts.Compression != "zstd" || !isMissingCompressionBlob(err, opts.Compression) || ctx.Err() != nil {
		return res, false, err
	}

	// Decode the layers without pushing, then retry the requested zstd export.
	if _, err := solve("uncompressed", false); err != nil {
		return nil, true, err
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	res, err = solve(opts.Compression, opts.Publish)

	return res, true, err
}

func isMissingCompressionBlob(err error, compression string) bool {
	st, ok := grpcerrors.AsGRPCStatus(err)

	return ok && st.Code() == codes.Unknown && st.Message() == fmt.Sprintf("failed to get compression blob %q: not found", compression)
}

func newDeploymentImage(ctx context.Context, c *client.Client, res *client.SolveResponse, tag, builderHostname string, allowRegistryRead bool) (*DeploymentImage, error) {
	id := res.ExporterResponse["containerimage.digest"]
	encoded := res.ExporterResponse["containerimage.descriptor"]
	output, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, err
	}

	descriptor := &Descriptor{}
	err = json.Unmarshal(output, descriptor)
	if err != nil {
		return nil, err
	}

	// Standard Buildkit doesn't attach manifest contents to the descriptor.
	if descriptor.Annotations.RawManifest == "" {
		manifest, err := readContent(ctx, c.ContentClient(), descriptor)
		if allowRegistryRead && status.Code(err) == codes.NotFound {
			// The worker may drop the manifest after publishing it. Read the
			// exact digest from the registry where the build pushed it.
			var registryErr error
			manifest, registryErr = readPushedBuildkitManifest(ctx, tag, descriptor.Digest)
			if registryErr != nil {
				return nil, fmt.Errorf("reading pushed BuildKit manifest: %w (worker read: %w)", registryErr, err)
			}
			err = nil
		}
		if err != nil {
			return nil, err
		}
		descriptor.Annotations.RawManifest = manifest
	}

	image := &DeploymentImage{
		ID:        id,
		Tag:       tag,
		Size:      descriptor.Bytes(),
		BuilderID: builderHostname,
		pinDigest: descriptor.Digest,
	}

	return image, nil
}

func workerHostname(ctx context.Context, c *client.Client) (string, error) {
	workers, err := c.ListWorkers(ctx)
	if err != nil {
		return "", err
	}
	var hostname string
	for _, w := range workers {
		hostname = w.Labels[label.Hostname]
	}

	return hostname, nil
}

type Descriptor struct {
	MediaType   string      `json:"mediaType,omitempty"`
	Digest      string      `json:"digest,omitempty"`
	Size        int64       `json:"size,omitempty"`
	Annotations Annotations `json:"annotations"`
}

func (d *Descriptor) Bytes() int64 {
	return d.Size + d.Annotations.Bytes()
}

type Annotations struct {
	RawManifest string `json:"depot.containerimage.manifest,omitempty"`
}

func (a *Annotations) Manifest() (*Manifest, error) {
	manifest := &Manifest{}
	err := json.Unmarshal([]byte(a.RawManifest), manifest)
	if err != nil {
		return nil, err
	}

	return manifest, nil
}

func (a *Annotations) Bytes() int64 {
	manifest, err := a.Manifest()
	if err != nil {
		log.Printf("failed to get manifest: %v", err)

		return 0
	}

	return manifest.Bytes()
}

type Manifest struct {
	SchemaVersion int             `json:"schemaVersion,omitempty"`
	MediaType     string          `json:"mediaType,omitempty"`
	Config        OCIDescriptor   `json:"config"`
	Layers        []OCIDescriptor `json:"layers,omitempty"`
}

func (m *Manifest) Bytes() int64 {
	size := m.Config.Size
	for _, layer := range m.Layers {
		size += layer.Size
	}

	return size
}

type OCIDescriptor struct {
	MediaType string `json:"mediaType,omitempty"`
	Digest    string `json:"digest,omitempty"`
	Size      int64  `json:"size,omitempty"`
}
