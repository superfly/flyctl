package imgsrc

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"

	packclient "github.com/buildpacks/pack/pkg/client"
	projectTypes "github.com/buildpacks/pack/pkg/project/types"
	dockerclient "github.com/moby/moby/client"
	"github.com/opencontainers/go-digest"
	"github.com/pkg/errors"
	"github.com/superfly/flyctl/internal/cmdfmt"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/metrics"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/terminal"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type buildpacksBuilder struct {
	packBuild func(context.Context, packclient.BuildOptions) error
}

func (*buildpacksBuilder) Name() string {
	return "Buildpacks"
}

func returnTrue(s string) bool {
	return true
}

func (b *buildpacksBuilder) Run(ctx context.Context, dockerFactory *dockerClientFactory, streams *iostreams.IOStreams, opts ImageOptions, build *build) (*DeploymentImage, string, error) {
	ctx, span := tracing.GetTracer().Start(ctx, "buildpacks_builder", trace.WithAttributes(opts.ToSpanAttributes()...))
	defer span.End()

	build.BuildStart()
	if !dockerFactory.mode.IsAvailable() {
		note := "docker daemon not available, skipping"
		span.AddEvent(note)
		terminal.Debug(note)
		build.BuildFinish()

		return nil, note, nil
	}

	if opts.Builder == "" {
		note := "no buildpack builder configured, skipping"
		terminal.Debug(note)
		span.AddEvent(note)
		build.BuildFinish()

		return nil, note, nil
	}

	builder := opts.Builder
	buildpacks := opts.Buildpacks

	span.SetAttributes(attribute.StringSlice("buildpacks", buildpacks))
	span.SetAttributes(attribute.String("builder", builder))

	build.BuilderInitStart()
	docker, err := dockerFactory.buildFn(ctx, build)
	if err != nil {
		build.BuilderInitFinish()
		build.BuildFinish()

		return nil, "", err
	}

	defer docker.Close() // skipcq: GO-S2307
	defer clearDeploymentTags(ctx, docker, opts.Tag)

	packBuild := b.packBuild
	if packBuild == nil {
		packClient, err := packclient.NewClient(packclient.WithDockerClient(docker), packclient.WithLogger(newPackLogger(streams.Out)))
		if err != nil {
			build.BuilderInitFinish()
			build.BuildFinish()
			tracing.RecordError(ctx, span, err, "failed to create packet client")

			return nil, "", err
		}
		packBuild = packClient.Build
	}
	build.BuilderInitFinish()

	build.ImageBuildStart()
	result, err := docker.Info(ctx, dockerclient.InfoOptions{})
	serverInfo := result.Info
	if err != nil {
		tracing.RecordError(ctx, span, err, "failed to fetch docker server info")
		terminal.Debug("error fetching docker server info:", err)
	} else {
		build.SetBuilderMetaPart2(false, serverInfo.ServerVersion, fmt.Sprintf("%s/%s/%s", serverInfo.OSType, serverInfo.Architecture, serverInfo.OSVersion))
	}

	cmdfmt.PrintBegin(streams.ErrOut, "Building image with Buildpacks")
	msg := fmt.Sprintf("docker host: %s %s %s", serverInfo.ServerVersion, serverInfo.OSType, serverInfo.Architecture)
	cmdfmt.PrintDone(streams.ErrOut, msg)

	span.AddEvent(msg)

	build.ContextBuildStart()
	excludes, err := readDockerignore(opts.WorkingDir, opts.IgnorefilePath, "")
	if err != nil {
		tracing.RecordError(ctx, span, err, "error reading .dockerignore")
		build.ContextBuildFinish()
		build.BuildFinish()

		return nil, "", errors.Wrap(err, "error reading .dockerignore")
	}
	build.ContextBuildFinish()

	if opts.BuildpacksDockerHost != "" {
		cmdfmt.PrintDone(streams.ErrOut, fmt.Sprintf("buildpacks docker host: %v", opts.BuildpacksDockerHost))
	}
	if len(opts.BuildpacksVolumes) > 0 {
		cmdfmt.PrintDone(streams.ErrOut, fmt.Sprintf("buildpacks volumes: %+v", opts.BuildpacksVolumes))
	}

	buildCtx, buildSpan := tracing.GetTracer().Start(ctx, "build_image",
		trace.WithAttributes(opts.ToSpanAttributes()...),
		trace.WithAttributes(
			attribute.String("type", "buildpack"),
			attribute.Bool("is_remote", dockerFactory.IsRemote()),
		),
	)
	var gid = -1
	var uid = -1
	err = packBuild(buildCtx, packclient.BuildOptions{
		AppPath:        opts.WorkingDir,
		Builder:        builder,
		ClearCache:     opts.NoCache,
		Image:          newCacheTag(opts.AppName),
		DockerHost:     opts.BuildpacksDockerHost,
		Buildpacks:     buildpacks,
		Env:            normalizeBuildArgs(opts.BuildArgs),
		UserID:         uid,
		GroupID:        gid,
		TrustBuilder:   returnTrue,
		AdditionalTags: []string{opts.Tag},
		ProjectDescriptor: projectTypes.Descriptor{
			Build: projectTypes.Build{
				Exclude: excludes,
			},
		},
		ContainerConfig: packclient.ContainerConfig{
			Volumes: opts.BuildpacksVolumes,
		},
	})
	build.ImageBuildFinish()
	build.BuildFinish()
	if err != nil {
		if dockerFactory.IsRemote() {
			buildSpan.AddEvent("bad build caused by remote builder failure")
			metrics.SendNoData(ctx, "remote_builder_failure")
		}
		buildSpan.SetAttributes(attribute.Bool("is_remote", dockerFactory.IsRemote()))
		tracing.RecordError(buildCtx, buildSpan, err, "failed to build image")
		buildSpan.End()

		var trialBuilder string
		if dockerFactory.trialBuilder && dockerFactory.usesRecreatableBuilder() && ctx.Err() == nil {
			trialBuilder = build.BuilderMeta.RemoteAppName
		}

		return nil, "", explainBuildpackError(err, trialBuilder, dockerFactory.mode)
	}

	buildSpan.End()

	cmdfmt.PrintDone(streams.ErrOut, "Building image done")

	var pushed digest.Digest
	pushedImage := DeploymentImage{Tag: opts.Tag}
	if opts.Publish {
		var imageID string
		if opts.ImageLabel != "" {
			built, err := docker.ImageInspect(ctx, opts.Tag)
			if err != nil {
				return nil, "", errors.Wrap(err, "could not inspect built image")
			}
			imageID = built.ID
		}

		build.PushStart()
		cmdfmt.PrintBegin(streams.ErrOut, "Pushing image to fly")

		var pushedDigest digest.Digest
		pushedImage, pushedDigest, err = pushDeploymentImage(ctx, docker, streams, opts, imageID)
		pushed = pushedDigest
		if err != nil {
			build.PushFinish()

			return nil, "", err
		}
		build.PushFinish()

		cmdfmt.PrintDone(streams.ErrOut, "Pushing image done")
	}

	di, err := findTaggedBuildImage(ctx, docker, dockerFactory.apiClient, opts, streams.ErrOut, pushed)
	if err != nil {
		tracing.RecordError(ctx, span, err, "failed to find build image")
		return nil, "", err
	}
	if pushedImage.Digest != "" {
		di.Tag = pushedImage.Tag
		di.Digest = pushedImage.Digest
	}
	span.SetAttributes(di.ToSpanAttributes()...)

	return di, "", nil
}

// Match Pack's complete lifecycle error so unrelated Docker and registry
// errors pass through.
func explainBuildpackError(err error, trialBuilder string, mode DockerDaemonType) error {
	switch err.Error() {
	case "executing lifecycle: unexpected EOF":
		if trialBuilder != "" && errors.Is(err, io.ErrUnexpectedEOF) && flyerr.GetErrorSuggestion(err) == "" {
			local := "--local-only"
			if mode.UseManagedBuilder() {
				// A pool request enables remote builds even when the user's
				// config routes them to the org's own builder.
				local += " --builder-pool=false"
			}
			hint := fmt.Sprintf("Trial Machines stop 5 minutes after they start. This may have interrupted your build. "+
				"Check `fly logs -a %s --no-tail` for \"Trial machine stopping\".\n"+
				"For longer builds, start Docker locally with Linux containers and retry with %s. Remove --remote-only if set.", trialBuilder, local)

			// Deploy traces link the returned error to the failed attempt by
			// pointer identity. WithSuggestion returns a value.
			return fmt.Errorf("%w", flyerr.WithSuggestion(err, hint))
		}
	case "executing lifecycle: failed with status code: 20":
		return fmt.Errorf("buildpack detection failed: no buildpack group matched the app. Check the build context and selected builder and buildpacks, or use a Dockerfile: %w", err)
	case "executing lifecycle: failed with status code: 51":
		return fmt.Errorf("a buildpack failed during the build phase. Check the preceding buildpack output: %w", err)
	}

	return err
}

func normalizeBuildArgs(buildArgs map[string]string) map[string]string {
	out := map[string]string{}

	maps.Copy(out, buildArgs)

	return out
}

func newPackLogger(out io.Writer) *packLogger {
	// pack blocks writes to the underlying writer for it's lifetime.
	// we need to use it too, so instead of giving pack stdout/stderr
	// give it a burner writer that we pipe to the target
	packR, packW := io.Pipe()

	go func() {
		io.Copy(out, packR)
		defer packR.Close()
	}()

	return &packLogger{
		w: &fdWrapper{
			Writer: packW,
			src:    out,
		},
		debug: os.Getenv("LOG_LEVEL") == "debug",
	}
}

type packLogger struct {
	w     io.Writer
	debug bool
}

func (l *packLogger) Debug(msg string) {
	if !l.debug {
		return
	}
	fmt.Fprint(l.w, cmdfmt.AppendMissingLineFeed(msg))
}

func (l *packLogger) Debugf(format string, v ...any) {
	if !l.debug {
		return
	}
	fmt.Fprint(l.w, cmdfmt.AppendMissingLineFeed(fmt.Sprintf(format, v...)))
}

func (l *packLogger) Info(msg string) {
	fmt.Fprint(l.w, cmdfmt.AppendMissingLineFeed(msg))
}

func (l *packLogger) Infof(format string, v ...any) {
	fmt.Fprint(l.w, cmdfmt.AppendMissingLineFeed(fmt.Sprintf(format, v...)))
}

func (l *packLogger) Warn(msg string) {
	fmt.Fprint(l.w, cmdfmt.AppendMissingLineFeed(msg))
}

func (l *packLogger) Warnf(format string, v ...any) {
	fmt.Fprint(l.w, cmdfmt.AppendMissingLineFeed(fmt.Sprintf(format, v...)))
}

func (l *packLogger) Error(msg string) {
	fmt.Fprint(l.w, cmdfmt.AppendMissingLineFeed(msg))
}

func (l *packLogger) Errorf(format string, v ...any) {
	fmt.Fprint(l.w, cmdfmt.AppendMissingLineFeed(fmt.Sprintf(format, v...)))
}

func (l *packLogger) Writer() io.Writer {
	return l.w
}

func (l *packLogger) IsVerbose() bool {
	return l.debug
}

// fdWrapper creates an io.Writer wrapper that writes to one Writer but reads Fd from another.
// this is used so we can pass the correct Fd through for terminal detection while
// still writing to our piped writer
type fdWrapper struct {
	io.Writer

	src io.Writer
}

type fdWriter interface {
	Fd() uintptr
}

func (w *fdWrapper) Fd() uintptr {
	if fd, ok := w.src.(fdWriter); ok {
		return fd.Fd()
	}

	return ^(uintptr(0))
}
