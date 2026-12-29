package imgsrc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/exporter/containerimage/exptypes"
	"github.com/moby/buildkit/identity"
	"github.com/moby/buildkit/session/secrets/secretsprovider"
	"github.com/moby/moby/api/types/jsonstream"
	"github.com/moby/moby/api/types/system"
	dockerclient "github.com/moby/moby/client"
	"github.com/moby/moby/client/pkg/jsonmessage"
	"github.com/moby/moby/client/pkg/progress"
	"github.com/moby/moby/client/pkg/streamformatter"
	"github.com/oklog/ulid/v2"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/pkg/errors"
	"github.com/superfly/flyctl/helpers"
	"github.com/superfly/flyctl/internal/cmdfmt"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/metrics"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/terminal"
	"github.com/tonistiigi/fsutil"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
)

type dockerfileBuilder struct{}

func (*dockerfileBuilder) Name() string {
	return "Dockerfile"
}

func (*dockerfileBuilder) usesDockerfile() {}

// lastProgressOutput is the same as progress.Output except
// that it only output with the last update. It is used in
// non terminal scenarios to suppress verbose messages
type lastProgressOutput struct {
	output progress.Output
}

// WriteProgress formats progress information from a ProgressReader.
func (out *lastProgressOutput) WriteProgress(prog progress.Progress) error {
	if !prog.LastUpdate {
		return nil
	}

	return out.output.WriteProgress(prog)
}

func makeBuildContext(dockerfile string, opts ImageOptions, isRemote bool) (io.ReadCloser, error) {
	archiveOpts := archiveOptions{
		sourcePath: opts.WorkingDir,
		compressed: isRemote,
	}

	var relativedockerfilePath string

	// copy dockerfile into the archive if it's outside the context dir
	if !isPathInRoot(dockerfile, opts.WorkingDir) {
		dockerfileData, err := os.ReadFile(dockerfile)
		if err != nil {
			return nil, errors.Wrap(err, "error reading Dockerfile")
		}
		archiveOpts.additions = map[string][]byte{
			"Dockerfile": dockerfileData,
		}
	} else {
		// pass the relative path to Dockerfile within the context
		p, err := filepath.Rel(opts.WorkingDir, dockerfile)
		if err != nil {
			return nil, err
		}
		// On Windows, convert \ to a slash / as the docker build will
		// run in a Linux VM at the end.
		relativedockerfilePath = filepath.ToSlash(p)
	}

	excludes, err := readDockerignore(opts.WorkingDir, opts.IgnorefilePath, relativedockerfilePath)
	if err != nil {
		return nil, errors.Wrap(err, "error reading .dockerignore")
	}
	archiveOpts.exclusions = excludes

	// Start tracking this build

	// Create the docker build context as a compressed tar stream
	r, err := archiveDirectory(archiveOpts)
	if err != nil {
		return nil, errors.Wrap(err, "error archiving build context")
	}

	return r, nil
}

func (*dockerfileBuilder) Run(ctx context.Context, dockerFactory *dockerClientFactory, streams *iostreams.IOStreams, opts ImageOptions, build *build) (*DeploymentImage, string, error) {
	ctx, span := tracing.GetTracer().Start(ctx, "dockerfile_builder", trace.WithAttributes(opts.ToSpanAttributes()...))
	defer span.End()

	build.BuildStart()
	if !dockerFactory.mode.IsAvailable() {
		// Where should debug messages be sent?
		terminal.Debug("docker daemon not available, skipping")
		build.BuildFinish()

		return nil, "", nil
	}

	var dockerfile string

	if opts.DockerfilePath != "" {
		if !helpers.FileExists(opts.DockerfilePath) {
			build.BuildFinish()
			err := fmt.Errorf("dockerfile '%s' not found", opts.DockerfilePath)
			tracing.RecordError(ctx, span, err, "failed to find dockerfile")

			return nil, "", err
		}
		dockerfile = opts.DockerfilePath
	} else {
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

			return nil, "", err
		}
		// On Windows, convert \ to a slash / as the docker build will
		// run in a Linux VM at the end.
		relDockerfile = filepath.ToSlash(p)
	}
	span.SetAttributes(attribute.String("relative_dockerfile_path", relDockerfile))

	build.BuilderInitStart()
	docker, err := dockerFactory.buildFn(ctx, build)
	if err != nil {
		build.BuildFinish()
		build.BuilderInitFinish()

		return nil, "", errors.Wrap(err, "error connecting to docker")
	}
	defer docker.Close() // skipcq: GO-S2307

	buildkitEnabled, err := buildkitEnabled(docker)
	terminal.Debugf("buildkitEnabled %v", buildkitEnabled)
	if err != nil {
		build.BuildFinish()
		build.BuilderInitFinish()
		tracing.RecordError(ctx, span, err, "failed to check for buildkit support")

		return nil, "", fmt.Errorf("error checking for buildkit support: %w", err)
	}

	span.SetAttributes(attribute.Bool("buildkit_enabled", buildkitEnabled))

	build.BuilderInitFinish()
	defer func() {
		// Don't untag images for remote builder, as people sometimes
		// run concurrent builds from CI that end up racing with each other
		// and one of them failing with 404 while calling docker.ImageInspect
		if dockerFactory.IsLocal() {
			clearDeploymentTags(ctx, docker, opts.Tag)
		}
	}()

	// Without Buildkit, we need to explicitly build a build context beforehand.
	var buildContext io.ReadCloser
	if !buildkitEnabled {
		build.ContextBuildStart()

		tb := render.NewTextBlock(ctx, "Creating build context")

		r, err := makeBuildContext(dockerfile, opts, dockerFactory.IsRemote())
		if err != nil {
			build.BuildFinish()
			build.ContextBuildFinish()
			tracing.RecordError(ctx, span, err, "failed to make build context")

			return nil, "", err
		}

		tb.Done("Creating build context done")

		build.ContextBuildFinish()

		// Setup an upload progress bar
		progressOutput := streamformatter.NewProgressOutput(streams.Out)
		if !streams.IsStdoutTTY() {
			progressOutput = &lastProgressOutput{output: progressOutput}
		}

		buildContext = progress.NewProgressReader(r, progressOutput, 0, "", "Sending build context to Docker daemon")
	}

	var imageID string

	build.ImageBuildStart()
	terminal.Debug("fetching docker server info")
	serverInfo, err := func() (system.Info, error) {
		infoCtx, cancel := context.WithTimeoutCause(ctx, 10*time.Second, fmt.Errorf("fetching Docker server info: %w", context.DeadlineExceeded))
		defer cancel()

		infoCtx, infoSpan := tracing.GetTracer().Start(infoCtx, "docker.info", trace.WithAttributes(attribute.Bool("builder.remote", dockerFactory.IsRemote())))
		defer infoSpan.End()
		infoCtx, finishHTTP := observeBuilderHTTP(infoCtx, infoSpan)
		info, err := docker.Info(infoCtx, dockerclient.InfoOptions{})
		finishHTTP(err)
		if err != nil {
			tracing.RecordCancellation(infoCtx, span)
		}

		return info.Info, err
	}()
	if err != nil {
		if dockerFactory.IsRemote() {
			metrics.SendNoData(ctx, "remote_builder_failure")
		}
		build.ImageBuildFinish()
		build.BuildFinish()
		tracing.RecordError(ctx, span, err, "failed to fetch docker server info")

		return nil, "", errors.Wrap(err, "error fetching docker server info")
	}

	docker_tb := render.NewTextBlock(ctx, "Building image with Docker")
	msg := fmt.Sprintf("docker host: %s %s %s", serverInfo.ServerVersion, serverInfo.OSType, serverInfo.Architecture)
	docker_tb.Done(msg)

	buildArgs, err := normalizeBuildArgsForDocker(opts.BuildArgs)
	if err != nil {
		build.ImageBuildFinish()
		build.BuildFinish()
		tracing.RecordError(ctx, span, err, "failed to parse build args")

		return nil, "", fmt.Errorf("error parsing build args: %w", err)
	}

	build.SetBuilderMetaPart2(buildkitEnabled, serverInfo.ServerVersion, fmt.Sprintf("%s/%s/%s", serverInfo.OSType, serverInfo.Architecture, serverInfo.OSVersion))
	if buildkitEnabled {
		imageID, err = runBuildKitBuild(ctx, docker, opts, dockerfile, buildArgs, dockerFactory.IsRemote() && !dockerFactory.usedWireguard)
		if err != nil {
			err = withBuilderCacheRecoveryAdvice(err, dockerFactory.usesRecreatableBuilder())
			if dockerFactory.IsRemote() {
				metrics.SendNoData(ctx, "remote_builder_failure")
			}
			build.ImageBuildFinish()
			build.BuildFinish()
			tracing.RecordError(ctx, span, err, "failed to build image")

			return nil, "", errors.Wrap(err, "error building")
		}
	} else {
		imageID, err = runClassicBuild(ctx, streams, docker, buildContext, opts, relDockerfile, buildArgs)
		if err != nil {
			if dockerFactory.IsRemote() {
				metrics.SendNoData(ctx, "remote_builder_failure")
			}
			build.ImageBuildFinish()
			build.BuildFinish()
			tracing.RecordError(ctx, span, err, "failed to build image")

			return nil, "", errors.Wrap(err, "error building")
		}
	}

	build.ImageBuildFinish()
	build.BuildFinish()
	cmdfmt.PrintDone(streams.ErrOut, "Building image done")

	var pushedDigest digest.Digest
	di := DeploymentImage{Tag: opts.Tag}
	if opts.Publish {
		build.PushStart()
		tb := render.NewTextBlock(ctx, "Pushing image to fly")
		di, pushedDigest, err = pushDeploymentImage(ctx, docker, streams, opts, imageID)
		if err != nil {
			build.PushFinish()

			return nil, "", err
		}
		build.PushFinish()

		tb.Done("Pushing image done")
	}

	img, err := docker.ImageInspect(ctx, imageID)
	if errdefs.IsNotFound(err) && opts.Publish && dockerFactory.apiClient != nil {
		recovered, lookupErr := resolveMissingBuildImage(ctx, dockerFactory.apiClient, opts, streams.ErrOut, imageID, pushedDigest, buildkitEnabled)
		if lookupErr != nil {
			return nil, "", fmt.Errorf("local image %s is missing: %w", imageID, lookupErr)
		}
		if recovered != nil {
			span.SetAttributes(recovered.ToSpanAttributes()...)

			return recovered, "", nil
		}
	}
	if err != nil {
		return nil, "", errors.Wrap(err, "count not find built image")
	}

	di.ID = img.ID
	di.Size = img.Size
	span.SetAttributes(di.ToSpanAttributes()...)

	return &di, "", nil
}

// A concurrent build can remove our local image after the push. Use the
// manifest in Docker's push receipt, or, for exporters without a receipt,
// require the pushed tag to still match the BuildKit result.
func resolveMissingBuildImage(ctx context.Context, api flyClient, opts ImageOptions, out io.Writer, imageID string, pushed digest.Digest, buildkit bool) (*DeploymentImage, error) {
	lookup := opts.Tag
	if pushed != "" {
		lookup += "@" + pushed.String()
	} else if buildkit {
		pushed, _ = digest.Parse(imageID)
	}
	if pushed == "" {
		return nil, nil
	}

	img, err := resolveImageWithRetry(ctx, api, opts.AppName, lookup, defaultImageWait, out)
	if err != nil || img == nil {
		return nil, err
	}
	if img.Digest != pushed.String() {
		return nil, nil
	}
	size, err := strconv.ParseInt(img.CompressedSize, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid registry image size: %w", err)
	}

	if imageID == "" {
		imageID = img.ID
	}

	return &DeploymentImage{ID: imageID, Tag: opts.Tag + "@" + img.Digest, Digest: img.Digest, Size: size}, nil
}

func normalizeBuildArgsForDocker(buildArgs map[string]string) (map[string]*string, error) {
	out := map[string]*string{}

	for k, v := range buildArgs {
		val := v
		out[k] = &val
	}

	return out, nil
}

func runClassicBuild(ctx context.Context, streams *iostreams.IOStreams, docker *dockerclient.Client, r io.ReadCloser, opts ImageOptions, dockerfilePath string, buildArgs map[string]*string) (imageID string, err error) {
	ctx, span := tracing.GetTracer().Start(ctx, "build_image",
		trace.WithAttributes(opts.ToSpanAttributes()...),
		trace.WithAttributes(attribute.String("type", "classic")),
	)
	defer span.End()

	platform := "linux/amd64"
	if p := os.Getenv("FLY_DEV_PLATFORM"); p != "" {
		platform = p
	}

	targetPlatform, err := platforms.Parse(platform)
	if err != nil {
		return "", errors.Wrap(err, "invalid Docker build platform")
	}
	options := dockerclient.ImageBuildOptions{
		Tags:        []string{opts.Tag},
		BuildArgs:   buildArgs,
		AuthConfigs: authConfigs(config.Tokens(ctx).Docker()),
		Platforms:   []ocispec.Platform{targetPlatform},
		Dockerfile:  dockerfilePath,
		Target:      opts.Target,
		NoCache:     opts.NoCache,
		Labels:      opts.Label,
	}

	resp, err := docker.ImageBuild(ctx, r, options)
	if err != nil {
		return "", errors.Wrap(err, "error building with docker")
	}
	defer resp.Body.Close() // skipcq: GO-S2307

	idCallback := func(m jsonstream.Message) {
		var aux struct{ ID string }
		if err := json.Unmarshal(*m.Aux, &aux); err != nil {
			fmt.Fprintf(streams.Out, "failed to parse aux message: %v", err)
		}
		imageID = aux.ID
	}

	if err := jsonmessage.DisplayJSONMessagesStream(resp.Body, streams.ErrOut, streams.StderrFd(), streams.IsStderrTTY(), idCallback); err != nil {
		return "", errors.Wrap(err, "error rendering build status stream")
	}

	return imageID, nil
}

func solveOptFromImageOptions(opts ImageOptions, dockerfilePath string, buildArgs map[string]*string) (client.SolveOpt, error) {
	// Fly.io only supports linux/amd64, but local Docker Engine could be running on ARM,
	// including Apple Silicon. Use FLY_DEV_PLATFORM to override for local testing.
	platform := "linux/amd64"
	if p := os.Getenv("FLY_DEV_PLATFORM"); p != "" {
		platform = p
	}

	attrs := map[string]string{
		"filename": filepath.Base(dockerfilePath),
		"target":   opts.Target,
		"platform": platform,
	}
	attrs["target"] = opts.Target
	if opts.NoCache {
		attrs["no-cache"] = ""
	}

	for k, v := range opts.Label {
		attrs["label:"+k] = v
	}

	for k, v := range buildArgs {
		if v == nil {
			continue
		}
		attrs["build-arg:"+k] = *v
	}

	dockerfileDir, err := fsutil.NewFS(filepath.Dir(dockerfilePath))
	if err != nil {
		return client.SolveOpt{}, err
	}
	contextDir, err := fsutil.NewFS(opts.WorkingDir)
	if err != nil {
		return client.SolveOpt{}, err
	}

	return client.SolveOpt{
		Frontend:      "dockerfile.v0",
		FrontendAttrs: attrs,
		LocalMounts: map[string]fsutil.FS{
			"dockerfile": dockerfileDir,
			"context":    contextDir,
		},
		// Docker Engine's worker only supports three exporters.
		// "moby" exporter works best for flyctl, since we want to keep images in
		// Docker Engine's image store. The others are exporting images to somewhere else.
		// https://github.com/moby/moby/blob/v20.10.24/builder/builder-next/worker/worker.go#L221
		Exports: []client.ExportEntry{
			{Type: "moby", Attrs: map[string]string{"name": opts.Tag}},
		},
	}, nil
}

func runBuildKitBuild(ctx context.Context, docker *dockerclient.Client, opts ImageOptions, dockerfilePath string, buildArgs map[string]*string, remoteHTTPS bool) (string, error) {
	ctx, span := tracing.GetTracer().Start(ctx, "build_image",
		trace.WithAttributes(opts.ToSpanAttributes()...),
		trace.WithAttributes(attribute.String("type", "buildkit")),
	)
	defer span.End()

	// Connect to Docker Engine's embedded Buildkit.
	var builderPassword func() string
	if remoteHTTPS {
		builderPassword = config.Tokens(ctx).Docker
	}
	dialer := client.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		return dialDockerBuildkit(ctx, docker, opts.AppName, builderPassword)
	})
	bc, err := client.New(buildkitTracingContext(ctx), "", dialer)
	if err != nil {
		return "", err
	}

	// BuildKit's session and status streams can outlive the build context.
	// Closing the client also cancels any pending gRPC connection attempt.
	closeClient := func() { _ = bc.Close() }
	stop := context.AfterFunc(ctx, closeClient)
	defer func() {
		if stop() {
			closeClient()
		}
	}()

	// Build the image.
	statusCh := make(chan *client.SolveStatus)
	buildCtx := ctx
	eg, ctx := errgroup.WithContext(ctx)
	eg.Go(newDisplay(statusCh))
	var imageID string
	eg.Go(func() error {
		options, err := solveOptFromImageOptions(opts, dockerfilePath, buildArgs)
		if err != nil {
			return err
		}
		secrets := make(map[string][]byte)
		for k, v := range opts.BuildSecrets {
			secrets[k] = []byte(v)
		}
		options.Session = append(
			options.Session,
			// To pull images from local Docker Engine with Fly's access token,
			// we need to pass the provider. Remote builders don't need that.
			newBuildkitAuthProvider(func() string {
				return config.Tokens(ctx).Docker()
			}),
			secretsprovider.FromMap(secrets),
		)

		options.Ref = identity.NewID()
		res, err := bc.Solve(withSolveContexts(ctx, buildCtx), nil, options, statusCh)
		if err != nil {
			if remoteHTTPS && ctx.Err() == nil && opts.ImageLabel == "" && deploymentLabel(opts.Tag) && solveDisconnected(err) {
				imageID = completedDockerSolve(ctx, dialer, docker, options.Ref, opts.Tag)
				span.SetAttributes(attribute.Bool("buildkit.solve.recovered", imageID != ""))
				if imageID != "" {
					return nil
				}
			}

			return err
		}
		imageID = res.ExporterResponse[exptypes.ExporterImageDigestKey]

		return nil
	})
	err = eg.Wait()

	if err != nil {
		return "", err
	}

	return imageID, nil
}

func pushToFlyWithDigest(ctx context.Context, docker *dockerclient.Client, streams *iostreams.IOStreams, tag string) (pushed digest.Digest, err error) {
	ctx, span := tracing.GetTracer().Start(ctx, "push_image_to_registry", trace.WithAttributes(attribute.String("tag", tag)))
	defer span.End()
	phase := "daemon_request"

	defer func() {
		if err != nil {
			span.SetAttributes(attribute.String("registry.push.failure_phase", phase))
			tracing.RecordError(ctx, span, err, "failed to push to fly registry")
		}
	}()

	metrics.Started(ctx, "image_push")
	sendImgPushMetrics := metrics.StartTiming(ctx, "image_push/duration")

	authTrace := new(pushAuthTrace)
	pushResp, err := docker.ImagePush(context.WithValue(ctx, pushAuthKey{}, authTrace), tag, dockerclient.ImagePushOptions{
		RegistryAuth: flyRegistryAuth(config.Tokens(ctx).Docker()),
	})
	authTrace.record(span)
	metrics.Status(ctx, "image_push", err == nil)

	if err != nil {
		// Docker can also return the upload URL in an HTTP error outside the stream.
		if message := err.Error(); uploadURL.MatchString(message) {
			err = errors.New(uploadURL.ReplaceAllString(message, "[registry upload]"))
		}
		return "", errors.Wrap(err, "error pushing image to registry")
	}
	defer pushResp.Close() // skipcq: GO-S2307
	sendImgPushMetrics()

	phase = "status_stream"
	receipt := &pushReceipt{decoder: json.NewDecoder(pushResp), tag: tag}
	err = jsonmessage.DisplayJSONMessagesStream(receipt, streams.ErrOut, streams.StderrFd(), streams.IsStderrTTY(), nil)
	if err != nil {
		var msgerr *jsonstream.Error

		if errors.As(err, &msgerr) {
			phase = "daemon_report"
			if registryPushResponseClosed(err) {
				phase = "response_closed"
			}
			if registryBlobHeaderTimeout(msgerr.Message, tag) {
				// Don't forward the upload URL (including its state) to logs or traces.
				phase = "blob_lookup_headers"
				if strings.HasPrefix(msgerr.Message, "failed commit on ref ") {
					phase = "layer_commit_headers"
				}
				return "", ErrRegistryBlobTimeout
			}
			if registryLayerWriteFailed(msgerr.Message, tag) {
				phase = "layer_write"
				return "", ErrRegistryLayerWrite
			}
			if registryBlobRequest(err, tag) {
				return "", errRegistryBlobBadGateway
			}
			// A rejected timeout or the second push can also carry upload state.
			msgerr.Message = uploadURL.ReplaceAllString(msgerr.Message, "[registry upload]")
			if msgerr.Message == "denied: requested access to the resource is denied" {
				return "", &RegistryUnauthorizedError{Tag: tag}
			}
		}

		return "", errors.Wrap(err, "error rendering push status stream")
	}

	return receipt.digest, nil
}

// Docker's renderer only calls back for aux messages. Inspect one raw message
// at a time and pass it through unchanged so Docker still renders progress
// and reports stream errors.
type pushReceipt struct {
	decoder  *json.Decoder
	pending  json.RawMessage
	tag      string
	digest   digest.Digest
	conflict bool
}

func (r *pushReceipt) Read(p []byte) (int, error) {
	if len(r.pending) == 0 {
		if err := r.decoder.Decode(&r.pending); err != nil {
			return 0, err
		}
		var m pushMessage
		if json.Unmarshal(r.pending, &m) == nil {
			r.observe(m)
		}
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]

	return n, nil
}

// Moby omits the legacy progress field. Keep it here so a progress update
// cannot be mistaken for a completed push.
type pushMessage struct {
	jsonstream.Message
	ProgressMessage string `json:"progress"`
}

// The containerd image store can send only this status, without an aux receipt.
var pushStatus = regexp.MustCompile(`^([a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}): digest: (sha256:[0-9a-f]{64}) size: ([1-9][0-9]*)$`)

func (r *pushReceipt) observe(m pushMessage) {
	var result struct {
		Tag, Digest string
		Size        int
	}
	if m.Aux != nil {
		if json.Unmarshal(*m.Aux, &result) != nil {
			return
		}
	} else {
		match := pushStatus.FindStringSubmatch(m.Status)
		if match == nil || m.ID != "" || m.Progress != nil || m.ProgressMessage != "" || m.Stream != "" {
			return
		}
		if _, err := strconv.ParseInt(match[3], 10, 64); err != nil {
			return
		}
		result.Tag, result.Digest = match[1], match[2]
	}
	if r.conflict || result.Tag == "" || strings.Contains(result.Tag, ":") || !strings.HasSuffix(r.tag, ":"+result.Tag) {
		return
	}
	d, err := digest.Parse(result.Digest)
	if err != nil || (r.digest != "" && r.digest != d) {
		r.digest, r.conflict = "", true
		return
	}
	r.digest = d
}

func pushDeploymentImage(ctx context.Context, docker *dockerclient.Client, streams *iostreams.IOStreams, opts ImageOptions, imageID string) (result DeploymentImage, resultDigest digest.Digest, retErr error) {
	image := DeploymentImage{Tag: opts.Tag}
	pushed, err := pushToFlyWithDigest(ctx, docker, streams, opts.Tag)
	if err == nil {
		image.pinDigest = pushed.String()
		return image, pushed, nil
	}
	// The digest-pinned path can perform several operations. Summarize the
	// recovery on the caller once, without retaining the original error text.
	operation, recovery := "other", "ineligible"
	defer func() {
		trace.SpanFromContext(ctx).AddEvent("registry.push.recovery", trace.WithAttributes(
			attribute.String("registry.push.failure", operation),
			attribute.String("registry.push.recovery", recovery),
			attribute.Bool("registry.push.recovered", retErr == nil),
		))
	}()
	if ctx.Err() != nil {
		recovery = "context_done"
		return image, pushed, err
	}
	var reason string
	switch {
	case errors.Is(err, ErrRegistryBlobTimeout):
		operation = "blob_headers"
		reason = "Registry blob request timed out."
	case errors.Is(err, errRegistryBlobBadGateway):
		operation = "blob_gateway"
		reason = "Registry returned 502 for a blob."
	case registryCredentialExpired(err):
		operation = "credential_expired"
		reason = "Registry credential expired during the image push."
	case registryPushResponseClosed(err), errors.Is(err, ErrRegistryLayerWrite):
		operation = "response_closed"
		if errors.Is(err, ErrRegistryLayerWrite) {
			operation = "layer_write"
		}
		reason = "Registry connection closed during the image push."
	default:
		return image, pushed, err
	}

	recovery = "tag_ineligible"
	switch {
	case opts.ImageLabel == "" && deploymentLabel(opts.Tag):
		fmt.Fprintln(streams.ErrOut, reason, "Retrying image push once.")
		recovery = "retry_tag"
		firstErr := err
		pushed, err = pushToFlyWithDigest(ctx, docker, streams, opts.Tag)
		image.pinDigest = pushed.String()
		if err != nil && IsRegistryBlobTransportError(firstErr) {
			return image, "", fmt.Errorf("%w (retry failed: %w)", firstErr, err)
		}
	case opts.ImageLabel != "" && imageID == "":
		recovery = "no_image_identity"
	case opts.ImageLabel != "":
		fmt.Fprintln(streams.ErrOut, reason, "Retrying the image built by digest.")
		recovery = "digest_pinned"
		verified, recoveryErr := pushBuiltManifest(ctx, docker, streams, opts.Tag, imageID)
		if recoveryErr != nil {
			return image, "", fmt.Errorf("%w (digest-pinned recovery failed: %w)", err, recoveryErr)
		}
		image.Digest = verified.String()
		image.Tag += "@" + image.Digest

		return image, verified, nil
	}

	return image, pushed, err
}

// ErrRegistryBlobTimeout identifies a push failure after the image was built.
// Switching builder transports must not restart the build or the retry budget.
var ErrRegistryBlobTimeout = errors.New("registry blob request timed out awaiting response headers")

// ErrRegistryLayerWrite marks a closed connection while uploading a built layer.
var ErrRegistryLayerWrite = errors.New("registry connection closed while writing an image layer")

// IsRegistryBlobTransportError identifies failures that must not restart the
// build or fall back to a different image after the push attempt.
func IsRegistryBlobTransportError(err error) bool {
	return errors.Is(err, ErrRegistryBlobTimeout) || errors.Is(err, ErrRegistryLayerWrite)
}

var errRegistryBlobBadGateway = errors.New("registry returned 502 for a blob")
var uploadURL = regexp.MustCompile(`(?i)https?://[^"\\\s]+(?:/blobs/uploads/|\?_state=)[^"\\\s]*`)

// Docker reports the upload digest as a query parameter, usually URL-escaped.
var layerUpload = regexp.MustCompile(`^[a-zA-Z0-9_-]+\?(?:_state=[a-zA-Z0-9_-]+(?:=|%3[Dd]){0,2}&)?digest=sha256(?::|%3[Aa])([a-f0-9]{64})$`)

func registryBlobHeaderTimeout(message, tag string) bool {
	request, ok := strings.CutSuffix(message, `": net/http: timeout awaiting response headers`)
	if !ok {
		return false
	}
	ref, err := name.NewTag(tag, name.StrictValidation)
	if err != nil || ref.RegistryStr() != registryAuth("").ServerAddress {
		return false
	}
	base := "https://" + ref.RegistryStr() + "/v2/" + ref.RepositoryStr() + "/blobs/"
	if blob, ok := strings.CutPrefix(request, `failed to do request: Head "`+base); ok {
		d, err := digest.Parse(blob)
		return err == nil && d.Algorithm() == digest.SHA256
	}

	commit, ok := strings.CutPrefix(request, `failed commit on ref "layer-`)
	if !ok {
		return false
	}
	layer, upload, ok := strings.Cut(commit, `": failed to do request: Put "`+base+"uploads/")
	if !ok {
		return false
	}
	match := layerUpload.FindStringSubmatch(upload)

	return match != nil && layer == "sha256:"+match[1]
}

func registryLayerWriteFailed(message, tag string) bool {
	request, connection, ok := strings.Cut(message, `": write tcp `)
	if !ok {
		return false
	}
	endpoints, cause, ok := strings.Cut(connection, ": ")
	if !ok {
		return false
	}
	switch cause {
	case "write: broken pipe", "write: connection reset by peer", "use of closed network connection":
	default:
		return false
	}
	local, peer, ok := strings.Cut(endpoints, "->")
	if !ok {
		return false
	}
	for _, endpoint := range []string{local, peer} {
		addr, err := netip.ParseAddrPort(endpoint)
		if err != nil || addr.Port() == 0 || addr.Addr().Zone() != "" {
			return false
		}
	}
	ref, err := name.NewTag(tag, name.StrictValidation)
	if err != nil || ref.RegistryStr() != registryAuth("").ServerAddress {
		return false
	}
	base := "https://" + ref.RegistryStr() + "/v2/" + ref.RepositoryStr() + "/blobs/uploads/"
	upload, ok := strings.CutPrefix(request, `failed to copy: failed to do request: Put "`+base)

	return ok && layerUpload.MatchString(upload)
}

func registryCredentialExpired(err error) bool {
	var msg *jsonstream.Error
	if !errors.As(err, &msg) {
		return false
	}

	return msg.Message == "unauthorized: token expired"
}

func registryPushResponseClosed(err error) bool {
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var msg *jsonstream.Error
	if !errors.As(err, &msg) {
		return false
	}

	return msg.Message == "EOF" || msg.Message == "unexpected EOF"
}

func deploymentLabel(tag string) bool {
	_, imageTag, _ := strings.Cut(tag, "/")
	_, label, _ := strings.Cut(imageTag, ":")
	id, ok := strings.CutPrefix(label, "deployment-")
	if !ok {
		return false
	}
	_, err := ulid.ParseStrict(id)

	return err == nil
}
func registryBlobRequest(err error, tag string) bool {
	var msg *jsonstream.Error
	if !errors.As(err, &msg) {
		return false
	}
	detail, ok := strings.CutSuffix(strings.TrimSuffix(msg.Message, " Bad Gateway"), ": 502")
	if !ok {
		return false
	}
	_, request, ok := strings.Cut(detail, "unexpected status from ")
	if !ok {
		return false
	}
	method, rawURL, ok := strings.Cut(request, " request to ")
	if !ok {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return false
	}
	host, imageTag, ok := strings.Cut(tag, "/")
	repo, _, tagged := strings.Cut(imageTag, ":")
	if !ok || !tagged || host != u.Host {
		return false
	}
	blob, ok := strings.CutPrefix(u.Path, "/v2/"+repo+"/blobs/")
	if !ok {
		return false
	}
	if method == "HEAD" {
		_, err := digest.Parse(blob)
		return err == nil
	}
	session, upload := strings.CutPrefix(blob, "uploads/")

	return method == "PUT" && upload && session != "" && !strings.Contains(session, "/")
}
