package imgsrc

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v5"
	dockerclient "github.com/moby/moby/client"
	"github.com/pkg/errors"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/dockerfileurl"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/sentry"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/terminal"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type ImageOptions struct {
	DepotProgress        *DepotProgress
	AppName              string
	WorkingDir           string
	DockerfilePath       string
	IgnorefilePath       string
	ImageRef             string
	BuildArgs            map[string]string
	ExtraBuildArgs       map[string]string
	BuildSecrets         map[string]string
	ImageLabel           string
	Publish              bool
	Tag                  string
	Target               string
	NoCache              bool
	BuiltIn              string
	BuiltInSettings      map[string]any
	Builder              string
	Buildpacks           []string
	Label                map[string]string
	BuildpacksDockerHost string
	BuildpacksVolumes    []string
	Compression          string
	CompressionLevel     int
}

func (io ImageOptions) ToSpanAttributes() []attribute.KeyValue {
	attrs := []attribute.KeyValue{
		attribute.String("imageoptions.app_name", io.AppName),
		attribute.String("imageoptions.work_dir", io.WorkingDir),
		attribute.String("imageoptions.dockerfile_path", dockerfileurl.ForDisplay(io.DockerfilePath)),
		attribute.String("imageoptions.ignorefile_path", io.IgnorefilePath),
		attribute.String("imageoptions.image.ref", io.ImageRef),
		attribute.String("imageoptions.image.label", io.ImageLabel),
		attribute.Bool("imageoptions.publish", io.Publish),
		attribute.String("imageoptions.tag", io.Tag),
		attribute.Bool("imageoptions.nocache", io.NoCache),
		attribute.String("imageoptions.builtin", io.BuiltIn),
		attribute.String("imageoptions.builder", io.BuiltIn),
		attribute.String("imageoptions.buildpacks_docker_host", io.BuildpacksDockerHost),
		attribute.StringSlice("imageoptions.buildpacks", io.Buildpacks),
		attribute.StringSlice("imageoptions.buildpacks_volumes", io.BuildpacksVolumes),
		attribute.String("imageoptions.compression", io.Compression),
		attribute.Int("imageoptions.compressionLevel", io.CompressionLevel),
	}

	if io.BuildArgs != nil {
		attrs = append(attrs, attribute.Bool("imageoptions.has_build_args", true))
	}

	if io.BuildSecrets != nil {
		attrs = append(attrs, attribute.Bool("imageoptions.has_build_secrets", true))
	}

	b, err := json.Marshal(io.BuiltInSettings)
	if err == nil {
		attrs = append(attrs, attribute.String("imageoptions.built_in_settings", string(b)))
	}

	b, err = json.Marshal(io.Label)
	if err == nil {
		attrs = append(attrs, attribute.String("imageoptions.labels", string(b)))
	}

	return attrs
}

type RefOptions struct {
	AppName    string
	WorkingDir string
	ImageRef   string
	ImageLabel string
	Publish    bool
	Tag        string
}

func (ro RefOptions) ToSpanAttributes() []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.String("refoptions.app_name", ro.AppName),
		attribute.String("refoptions.work_dir", ro.WorkingDir),
		attribute.String("refoptions.image.ref", ro.ImageRef),
		attribute.String("refoptions.image.label", ro.ImageLabel),
		attribute.Bool("refoptions.publish", ro.Publish),
		attribute.String("refoptions.tag", ro.Tag),
	}
}

type DeploymentImage struct {
	// A local Docker reference was retagged and pushed.
	PushedLocalImage bool `json:"-"`
	ExplicitPin      bool `json:"-"`

	ID        string
	Tag       string
	Digest    string
	Size      int64
	BuildID   int64
	BuilderID string
	Labels    map[string]string

	// Only a push receipt or an explicit request can pin the deploy before
	// release. A registry tag lookup may have returned a cached digest.
	pinDigest string
}

func (di *DeploymentImage) ImagePin() string {
	if di.pinDigest == "" || strings.Contains(di.Tag, "@") {
		return ""
	}
	return di.Tag + "@" + di.pinDigest
}

func (di *DeploymentImage) String() string {
	if di == nil {
		return "<nil>"
	}

	if di.Digest == "" {
		return di.Tag
	}

	tag, _, _ := strings.Cut(di.Tag, "@")

	return fmt.Sprintf("%s@%s", tag, di.Digest)
}

func (di *DeploymentImage) ToSpanAttributes() []attribute.KeyValue {
	attrs := []attribute.KeyValue{
		attribute.String("image.id", di.ID),
		attribute.String("image.tag", di.Tag),
		attribute.Int64("image.size", di.Size),
	}

	b, err := json.Marshal(di.Labels)
	if err == nil {
		attrs = append(attrs, attribute.String("image.labels", string(b)))
	}

	return attrs
}

type Resolver struct {
	// appName is the name of the app that the resolver is going to build.
	appName              string
	apiClient            flyutil.Client
	heartbeatFn          func(ctx context.Context, client *http.Client, req *http.Request) error
	replacement          *BuilderReplacement
	connectOverWireguard bool
	// provisioner is responsible for provisioning a builder machine remotely.
	provisioner *Provisioner
	// dockerFactory is a factory for creating docker clients.
	// Some strategies don't need it, but it won't be nil.
	dockerFactory *dockerClientFactory
	// dockerfileMaterializer is shared by deploy retries so a remote Dockerfile
	// is fetched once and reused across builder connection failover.
	dockerfileMaterializer *DockerfileMaterializer
	depotFallback          *DepotFallback
}

type StopSignal struct {
	Chan chan struct{}
	once sync.Once
}

// limit stored logs to 4KB; take suffix if longer
const logLimit int = 4096

// ResolveReference returns an Image give an reference using either the local docker daemon or remote registry
func (r *Resolver) ResolveReference(ctx context.Context, streams *iostreams.IOStreams, opts RefOptions) (img *DeploymentImage, err error) {
	ctx, span := tracing.GetTracer().Start(ctx, "resolve_reference")
	defer span.End()

	strategies := []imageResolver{
		&localImageResolver{},
		&remoteImageResolver{flyApi: r.apiClient},
	}

	bld, err := r.createImageBuild(ctx, strategies, opts)
	if err != nil {
		span.AddEvent(fmt.Sprintf("failed to create image build. err=%s", err.Error()))
		terminal.Warnf("failed to create build in graphql: %v\n", err)
	}

	for _, s := range strategies {
		terminal.Debugf("Trying '%s' strategy\n", s.Name())
		bld.ResetTimings()
		bld.BuildAndPushStart()
		var note string
		img, note, err = s.Run(ctx, r.dockerFactory, streams, opts, bld)
		terminal.Debugf("result image:%+v error:%v\n", img, err)
		if err != nil {
			bld.BuildAndPushFinish()
			bld.FinishImageStrategy(s, true /* failed */, err, note)
			r.finishBuild(ctx, bld, true /* failed */, err.Error(), nil)
			tracing.RecordError(ctx, span, err, "failed to resolve image")

			return nil, err
		}
		if img != nil {
			bld.BuildAndPushFinish()
			bld.FinishImageStrategy(s, false /* success */, nil, note)
			buildResult, err := r.finishBuild(ctx, bld, false /* completed */, "", img)
			if err == nil && buildResult != nil {
				// we should only set the image's buildID if we push the build info to web
				img.BuildID = buildResult.BuildId
			}

			return img, nil
		}
		bld.BuildAndPushFinish()
		bld.FinishImageStrategy(s, true /* failed */, nil, note)
		span.AddEvent(fmt.Sprintf("failed to resolve image with strategy %s", s.Name()))

	}

	r.finishBuild(ctx, bld, true /* failed */, "no strategies resulted in an image", nil)
	err = fmt.Errorf("could not find image %q", opts.ImageRef)
	tracing.RecordError(ctx, span, err, "failed to resolve image")

	return nil, err
}

// BuildImage converts source code to an image using a Dockerfile, buildpacks, or builtins.
func (r *Resolver) BuildImage(ctx context.Context, streams *iostreams.IOStreams, opts ImageOptions) (img *DeploymentImage, err error) {
	ctx, span := tracing.GetTracer().Start(ctx, "build_image", trace.WithAttributes(opts.ToSpanAttributes()...))
	defer span.End()

	materializer := r.dockerfileMaterializer
	if materializer == nil {
		materializer = NewDockerfileMaterializer()
		defer func() {
			if cleanupErr := materializer.Close(); cleanupErr != nil {
				img = nil
				err = stderrors.Join(err, cleanupErr)
			}
		}()
	}

	if !r.dockerFactory.mode.IsAvailable() {
		err := errors.New("docker is unavailable to build the deployment image")
		tracing.RecordError(ctx, span, err, "docker is unavailable to build the deployment image")

		return nil, err
	}

	if r.depotFallback.usingDocker() {
		opts = *r.depotFallback.dockerOptions
	} else if opts.Tag == "" {
		opts.Tag = NewDeploymentTag(opts.AppName, opts.ImageLabel)
	}

	span.SetAttributes(attribute.String("tag", opts.Tag))

	// Warn early if the build context we're about to upload looks unexpectedly
	// large, so users can spot a missing .dockerignore entry before the slow
	// transfer happens. Best-effort: never blocks the build.
	warnOnLargeBuildContext(streams, opts, flag.GetString(ctx, flag.BuildContextWarnSizeName))

	strategies := []imageBuilder{}

	var builderScope depotBuilderScope
	builderScopeString := flag.GetString(ctx, "depot-scope")

	switch builderScopeString {
	case "org", "":
		builderScope = DepotBuilderScopeOrganization
	case "app":
		builderScope = DepotBuilderScopeApp
	default:
		return nil, fmt.Errorf("invalid depot-scope value. must be 'org' or 'app'")
	}

	if r.depotFallback.usingDocker() {
		strategies = append(strategies, &dockerfileBuilder{})
	} else if r.provisioner.UseBuildkit() {
		strategies = append(strategies, NewBuildkitBuilder(flag.GetBuildkitAddr(ctx), r.provisioner, r.connectOverWireguard, r.replacement))
	} else if r.dockerFactory.mode.UseNixpacks() {
		flapsClient := flapsutil.ClientFromContext(ctx)
		app, err := flapsClient.GetApp(ctx, opts.AppName)
		if err != nil {
			return nil, err
		}
		org, err := uiexutil.AppOrganization(ctx, app)
		if err != nil {
			return nil, err
		}
		strategies = append(strategies, &nixpacksBuilder{provisioner: NewProvisionerUiexOrg(org)})
	} else if (r.dockerFactory.mode.UseDepot() && !r.dockerFactory.mode.UseManagedBuilder()) && len(opts.Buildpacks) == 0 && opts.Builder == "" && opts.BuiltIn == "" {
		strategies = append(strategies, &DepotBuilder{Scope: builderScope})
		if r.depotFallback != nil && (r.dockerFactory.mode.AllowLocal() || r.dockerFactory.mode.AllowRemote()) {
			strategies = append(strategies, &dockerfileBuilder{})
		}
	} else {
		strategies = []imageBuilder{
			&buildpacksBuilder{},
			&dockerfileBuilder{},
			&builtinBuilder{},
		}
	}

	strategiesString := []string{}
	for _, strategy := range strategies {
		strategiesString = append(strategiesString, strategy.Name())
	}

	span.SetAttributes(attribute.String("strategies", strings.Join(strategiesString, ",")))

	return r.buildImageWithStrategies(ctx, streams, opts, strategies, materializer)
}

func (r *Resolver) buildImageWithStrategies(ctx context.Context, streams *iostreams.IOStreams, opts ImageOptions, strategies []imageBuilder, materializer *DockerfileMaterializer) (*DeploymentImage, error) {
	bld, err := r.createBuild(ctx, strategies, opts)
	if err != nil {
		terminal.Warnf("failed to create build in graphql: %v\n", err)
	}
	for i, s := range strategies {
		terminal.Debugf("Trying '%s' strategy\n", s.Name())
		bld.ResetTimings()
		bld.BuildAndPushStart()
		var note string
		img, note, err := runImageBuilder(ctx, s, r.dockerFactory, streams, opts, bld, materializer)
		terminal.Debugf("result image:%+v error:%v\n", img, err)
		if err != nil {
			bld.BuildAndPushFinish()
			bld.FinishStrategy(s, true /* failed */, err, note)
			if s.Name() == "depot.dev" && r.depotFallback != nil && i+1 < len(strategies) &&
				!contextEnded(ctx) && isDepotFallbackError(err) {
				r.depotFallback.dockerOptions = &opts
				if _, ok := stderrors.AsType[*depotCertificateError](err); ok {
					fmt.Fprintln(streams.ErrOut, "After two Depot failures (x509: certificate signed by unknown authority), retrying with a Docker builder...")
				} else {
					fmt.Fprintln(streams.ErrOut, "Depot builder setup failed; retrying with a Docker builder...")
				}

				continue
			}
			r.finishBuild(ctx, bld, true /* failed */, err.Error(), nil)

			return nil, err
		}
		if img != nil {
			bld.BuildAndPushFinish()
			bld.FinishStrategy(s, false /* success */, nil, note)
			buildResult, err := r.finishBuild(ctx, bld, false /* completed */, "", img)
			if err == nil && buildResult != nil {
				// we should only set the image's buildID if we push the build info to web
				img.BuildID = buildResult.BuildId
			}
			img.BuilderID = bld.BuilderMeta.RemoteMachineId

			if opts.Publish {
				r.waitForPushedImage(ctx, streams, img.Tag)
			}

			return img, nil
		}
		bld.BuildAndPushFinish()
		bld.FinishStrategy(s, true /* failed */, nil, note)
	}

	r.finishBuild(ctx, bld, true /* failed */, "no strategies resulted in an image", nil)

	return nil, errors.New("app does not have a Dockerfile or buildpacks configured. See https://docs.fly.io/reference/configuration#the-build-section")
}

// waitForPushedImage holds the deploy until the image it just pushed resolves,
// so machines are not updated to an image the registry does not serve yet.
// It only warns when the image never appears: the lookup is a safeguard, and
// a deploy that would succeed should not fail on it.
func (r *Resolver) waitForPushedImage(ctx context.Context, streams *iostreams.IOStreams, ref string) {
	if r.apiClient == nil || ref == "" {
		return
	}
	ctx, span := tracing.GetTracer().Start(ctx, "wait_for_pushed_image", trace.WithAttributes(attribute.String("tag", ref)))
	defer span.End()

	img, err := resolveImageWithRetry(ctx, r.apiClient, r.appName, ref, defaultImageWait, streams.ErrOut)
	switch {
	case err != nil:
		tracing.RecordError(ctx, span, err, "failed to resolve pushed image")
		terminal.Warnf("Could not confirm that the registry has %s: %v\n", ref, err)
	case img == nil:
		span.AddEvent("pushed image not found")
		terminal.Warnf("Could not confirm that the registry has %s\n", ref)
	}
}

func (r *Resolver) createImageBuild(ctx context.Context, strategies []imageResolver, opts RefOptions) (*build, error) {
	strategiesAvailable := make([]string, 0)
	for _, r := range strategies {
		strategiesAvailable = append(strategiesAvailable, r.Name())
	}
	imageOps := &fly.BuildImageOptsInput{
		ImageLabel: opts.ImageLabel,
		ImageRef:   opts.ImageRef,
		Publish:    opts.Publish,
		Tag:        opts.Tag,
	}

	return r.createBuildGql(ctx, strategiesAvailable, imageOps)
}

func (r *Resolver) createBuild(ctx context.Context, strategies []imageBuilder, opts ImageOptions) (*build, error) {
	strategiesAvailable := make([]string, 0)
	for _, s := range strategies {
		strategiesAvailable = append(strategiesAvailable, s.Name())
	}
	imageOpts := &fly.BuildImageOptsInput{
		BuildArgs:       opts.BuildArgs,
		BuildPacks:      opts.Buildpacks,
		Builder:         opts.Builder,
		BuiltIn:         opts.BuiltIn,
		BuiltInSettings: opts.BuiltInSettings,
		DockerfilePath:  dockerfileurl.ForDisplay(opts.DockerfilePath),
		ExtraBuildArgs:  opts.ExtraBuildArgs,
		ImageLabel:      opts.ImageLabel,
		ImageRef:        opts.ImageRef,
		NoCache:         opts.NoCache,
		Publish:         opts.Publish,
		Tag:             opts.Tag,
		Target:          opts.Target,
	}

	return r.createBuildGql(ctx, strategiesAvailable, imageOpts)
}

func (r *Resolver) createBuildGql(ctx context.Context, strategiesAvailable []string, imageOpts *fly.BuildImageOptsInput) (*build, error) {
	ctx, span := tracing.GetTracer().Start(ctx, "web.create_build")
	defer span.End()

	uiexClient := uiexutil.ClientFromContext(ctx)

	builderType := "remote"
	switch {
	case r.dockerFactory.mode.PrefersLocal():
		builderType = "local"
	case r.dockerFactory.mode.UseDepot():
		builderType = "depot.dev"
	case r.dockerFactory.mode.UseNixpacks():
		builderType = "local"
	}

	input := uiex.CreateBuildRequest{
		AppName:             r.appName,
		BuilderType:         builderType,
		MachineId:           "",
		StrategiesAvailable: strategiesAvailable,
	}
	resp, err := uiexClient.CreateBuild(ctx, input)
	if err != nil {
		var gqlErr *gqlerror.Error
		isAppNotFoundErr := errors.As(err, &gqlErr) && gqlErr.Path.String() == "createBuild" && gqlErr.Message == "Could not find App"
		if !isAppNotFoundErr {
			sentry.CaptureException(err,
				sentry.WithTraceID(ctx),
				sentry.WithTag("feature", "build-api-create-build"),
				sentry.WithContexts(map[string]sentry.Context{
					"app": map[string]any{
						"name": input.AppName,
					},
					"builder": map[string]any{
						"type": input.BuilderType,
					},
				}),
			)
		}
		span.SetAttributes(attribute.Bool("is_app_not_found_error", isAppNotFoundErr))
		tracing.RecordError(ctx, span, err, "failed to create build")

		return newFailedBuild(), err
	}

	b := newBuild(resp.Id, false)
	// TODO: maybe try to capture SIGINT, SIGTERM and send r.FinishBuild(). I tried, and it usually segfaulted. (tvd, 2022-10-14)
	return b, nil
}

func limitLogs(log string) string {
	if len(log) > logLimit {
		return log[len(log)-logLimit:]
	}

	return log
}

type build struct {
	CreateApiFailed bool
	BuildId         int64
	BuilderMeta     *uiex.BuilderMeta
	StrategyResults []uiex.BuildStrategyAttempt
	Timings         *uiex.BuildTimings
	StartTimes      *uiex.BuildTimings
}

func newFailedBuild() *build {
	return newBuild(0, true)
}

func newBuild(buildId int64, createApiFailed bool) *build {
	return &build{
		CreateApiFailed: createApiFailed,
		BuildId:         buildId,
		BuilderMeta:     &uiex.BuilderMeta{},
		StrategyResults: make([]uiex.BuildStrategyAttempt, 0),
		StartTimes:      &uiex.BuildTimings{},
		Timings: &uiex.BuildTimings{
			BuildAndPushMs: -1,
			BuilderInitMs:  -1,
			BuildMs:        -1,
			ContextBuildMs: -1,
			ImageBuildMs:   -1,
			PushMs:         -1,
		},
	}
}

type builderType string

const (
	remoteBuilderType builderType = "remote"
	localBuilderType  builderType = "local"
	depotBuilderType  builderType = "depot.dev"
)

func (b *build) SetBuilderMetaPart1(builderType builderType, remoteAppName string, remoteMachineId string) {
	if b == nil {
		return
	}

	b.BuilderMeta.BuilderType = string(builderType)
	b.BuilderMeta.RemoteAppName = remoteAppName
	b.BuilderMeta.RemoteMachineId = remoteMachineId
}

func (b *build) SetBuilderMetaPart2(buildkitEnabled bool, dockerVersion string, platform string) {
	b.BuilderMeta.BuildkitEnabled = buildkitEnabled
	b.BuilderMeta.DockerVersion = dockerVersion
	b.BuilderMeta.Platform = platform
}

// call this at the start of each strategy to restart all the timers
func (b *build) ResetTimings() {
	b.StartTimes = &uiex.BuildTimings{}
	b.Timings = &uiex.BuildTimings{
		BuildAndPushMs: -1,
		BuilderInitMs:  -1,
		BuildMs:        -1,
		ContextBuildMs: -1,
		ImageBuildMs:   -1,
		PushMs:         -1,
	}
}

func (b *build) BuildAndPushStart() {
	b.StartTimes.BuildAndPushMs = time.Now().UnixMilli()
}

func (b *build) BuildAndPushFinish() {
	b.Timings.BuildAndPushMs = time.Now().UnixMilli() - b.StartTimes.BuildAndPushMs
}

func (b *build) BuilderInitStart() {
	b.StartTimes.BuilderInitMs = time.Now().UnixMilli()
}

func (b *build) BuilderInitFinish() {
	b.Timings.BuilderInitMs = time.Now().UnixMilli() - b.StartTimes.BuilderInitMs
}

func (b *build) BuildStart() {
	b.StartTimes.BuildMs = time.Now().UnixMilli()
}

func (b *build) BuildFinish() {
	b.Timings.BuildMs = time.Now().UnixMilli() - b.StartTimes.BuildMs
}

func (b *build) ContextBuildStart() {
	b.StartTimes.ContextBuildMs = time.Now().UnixMilli()
}

func (b *build) ContextBuildFinish() {
	b.Timings.ContextBuildMs = time.Now().UnixMilli() - b.StartTimes.ContextBuildMs
}

func (b *build) ImageBuildStart() {
	b.StartTimes.ImageBuildMs = time.Now().UnixMilli()
}

func (b *build) ImageBuildFinish() {
	b.Timings.ImageBuildMs = time.Now().UnixMilli() - b.StartTimes.ImageBuildMs
}

func (b *build) PushStart() {
	b.StartTimes.PushMs = time.Now().UnixMilli()
}

func (b *build) PushFinish() {
	b.Timings.PushMs = time.Now().UnixMilli() - b.StartTimes.PushMs
}

func (b *build) finishStrategyCommon(strategy string, failed bool, err error, note string) {
	result := "failed"
	if !failed {
		result = "success"
	}
	errMsg := ""
	if err != nil {
		errMsg = err.Error()
	}
	r := uiex.BuildStrategyAttempt{
		Strategy: strategy,
		Result:   result,
		Error:    limitLogs(errMsg),
		Note:     limitLogs(note),
	}
	b.StrategyResults = append(b.StrategyResults, r)
}

func (b *build) FinishStrategy(strategy imageBuilder, failed bool, err error, note string) {
	b.finishStrategyCommon(strategy.Name(), failed, err, note)
}

func (b *build) FinishImageStrategy(strategy imageResolver, failed bool, err error, note string) {
	b.finishStrategyCommon(strategy.Name(), failed, err, note)
}

type buildResult struct {
	BuildId         int64
	Status          string
	wallclockTimeMs int
}

// depotFinishContext preserves the normal client budget while the parent is live.
// Once the parent ends, only the result notification gets a bounded grace period.
func depotFinishContext(parent context.Context, grace time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	stop := context.AfterFunc(parent, func() {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-timer.C:
			cancel()
		case <-ctx.Done():
		}
	})

	return ctx, func() { stop(); cancel() }
}

func (r *Resolver) finishBuild(ctx context.Context, build *build, failed bool, logs string, img *DeploymentImage) (*buildResult, error) {
	if build.CreateApiFailed {
		terminal.Debug("Skipping FinishBuild() gql call, because CreateBuild() failed.\n")

		return nil, nil
	}
	uiexClient := uiexutil.ClientFromContext(ctx)

	status := "failed"
	if !failed {
		status = "completed"
	}
	input := uiex.FinishBuildRequest{
		BuildId:             build.BuildId,
		AppName:             r.appName,
		MachineId:           "",
		Status:              status,
		Logs:                limitLogs(logs),
		BuilderMeta:         *build.BuilderMeta,
		StrategiesAttempted: build.StrategyResults,
		Timings:             *build.Timings,
	}
	if img != nil {
		input.FinalImage = uiex.BuildFinalImage{
			Id:        img.ID,
			Tag:       img.Tag,
			SizeBytes: img.Size,
		}
	}
	// A canceled Depot build must still get a bounded chance to report its
	// acquisition target. Detach only this result notification, not the build
	// or SDK cleanup. Keep context values (auth, tracing, config) intact.
	if failed && build.BuilderMeta.BuilderType == string(depotBuilderType) {
		var cancel context.CancelFunc
		ctx, cancel = depotFinishContext(ctx, 3*time.Second)
		defer cancel()
	}
	resp, err := uiexClient.FinishBuild(ctx, input)
	if err != nil {
		terminal.Warnf("failed to finish build in graphql: %v\n", err)
		sentry.CaptureException(err,
			sentry.WithTraceID(ctx),
			sentry.WithTag("feature", "build-api-finish-build"),
			sentry.WithContexts(map[string]sentry.Context{
				"app": map[string]any{
					"name": r.dockerFactory.appName,
				},
				"sourceBuild": map[string]any{
					"id": build.BuildId,
				},
				"builder": map[string]any{
					"type":            build.BuilderMeta.BuilderType,
					"appName":         build.BuilderMeta.RemoteAppName,
					"machineId":       build.BuilderMeta.RemoteMachineId,
					"dockerVersion":   build.BuilderMeta.DockerVersion,
					"buildkitEnabled": build.BuilderMeta.BuildkitEnabled,
				},
			}),
		)

		return nil, err
	}

	return &buildResult{
		BuildId:         resp.Id,
		Status:          resp.Status,
		wallclockTimeMs: resp.WallclockTimeMs,
	}, nil
}

type httpError struct {
	StatusCode int
	Body       string
}

func (e httpError) Error() string {
	return fmt.Sprintf("%s (http: %d)", e.Body, e.StatusCode)
}

func heartbeat(ctx context.Context, client *http.Client, req *http.Request) error {
	ctx, span := tracing.GetTracer().Start(ctx, "heartbeat")
	defer span.End()

	ctx, cancel := context.WithTimeoutCause(ctx, 10*time.Second, fmt.Errorf("sending remote builder heartbeat: %w", context.DeadlineExceeded))
	defer cancel()

	requestCtx, finishHTTP := observeBuilderHTTP(ctx, span)
	resp, err := client.Do(req.Clone(requestCtx))
	finishHTTP(err)
	if err != nil {
		tracing.RecordError(ctx, span, err, "failed to check heartbeat")

		return err
	}
	defer resp.Body.Close() // skipcq: GO-S2307

	span.SetAttributes(attribute.Int("status_code", resp.StatusCode))
	if 200 <= resp.StatusCode && resp.StatusCode < 300 {
		return nil
	}

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		tracing.RecordError(ctx, span, err, "failed to read response body")

		return &httpError{StatusCode: resp.StatusCode, Body: err.Error()}
	}

	description := "heartbeat refused"
	if resp.StatusCode == http.StatusNotFound {
		description = "no heartbeat endpoint"
	}
	err = &httpError{StatusCode: resp.StatusCode, Body: string(b)}
	tracing.RecordError(ctx, span, err, description)

	return err
}

// For remote builders send a periodic heartbeat during build to ensure machine stays alive
// This is a noop for local builders
func (r *Resolver) StartHeartbeat(ctx context.Context) (*StopSignal, error) {
	ctx, span := tracing.GetTracer().Start(ctx, "start_heartbeat")
	defer span.End()

	if !r.dockerFactory.remote || r.dockerFactory.mode.UseDepot() || r.provisioner.UseBuildkit() {
		span.AddEvent("won't check heartbeat of non-remote build")

		return nil, nil
	}

	span.SetAttributes(attribute.String("builder_app_name", r.dockerFactory.appName))

	errMsg := "Failed to start remote builder heartbeat: %v\n"
	dockerClient, err := r.dockerFactory.remoteFn(ctx, nil)
	if err != nil {
		terminal.Warnf(errMsg, err)

		return nil, err
	}
	// Moby owns a separate transport. Only the heartbeat client needs to
	// stay open for the duration of the build.
	defer dockerClient.Close()
	heartbeatClient := dockerClient.heartbeat
	heartbeatUrl, err := getHeartbeatUrl(dockerClient.Client)
	if err != nil {
		terminal.Warnf(errMsg, err)
		tracing.RecordError(ctx, span, err, "failed to get heartbeaturl")

		return nil, err
	}

	span.SetAttributes(attribute.String("heartbeat_url", heartbeatUrl))
	heartbeatReq, err := http.NewRequestWithContext(ctx, http.MethodGet, heartbeatUrl, http.NoBody)
	if err != nil {
		terminal.Warnf(errMsg, err)
		tracing.RecordError(ctx, span, err, "failed to get http request")

		return nil, err
	}
	heartbeatReq.Header.Set("User-Agent", fmt.Sprintf("flyctl/%s", buildinfo.Version().String()))
	sendHeartbeat := func() error {
		req := heartbeatReq.Clone(ctx)
		req.SetBasicAuth(r.dockerFactory.appName, config.Tokens(ctx).Docker())
		return r.heartbeatFn(ctx, heartbeatClient, req)
	}

	terminal.Debugf("Sending remote builder heartbeat pulse to %s...\n", heartbeatUrl)

	span.AddEvent("sending first heartbeat")
	_, err = backoff.Retry(ctx, func() (any, error) {
		return nil, sendHeartbeat()
	}, backoff.WithMaxTries(3))
	if err != nil {
		heartbeatClient.CloseIdleConnections()
		var h *httpError
		if errors.As(err, &h) {
			if h.StatusCode == http.StatusNotFound {
				terminal.Debugf("This builder doesn't have the heartbeat endpoint %s\n", heartbeatUrl)

				return nil, nil
			}
		} else {
			terminal.Debugf("Remote builder heartbeat pulse failed, not going to run heartbeat: %v\n", err)
		}
		tracing.RecordError(ctx, span, err, "Remote builder heartbeat pulse failed, not going to run heartbeat")

		return nil, fmt.Errorf("failed to send first heartbeat: %w", err)
	}

	// We timeout on idleness every 10 minutes on the server, so sending a pulse every 2 minutes to make sure we don't get timed out seems cool
	pulseInterval := 2 * time.Minute
	maxTime := 1 * time.Hour

	done := StopSignal{Chan: make(chan struct{})}
	time.AfterFunc(maxTime, func() { done.Stop() })

	go func() {
		defer heartbeatClient.CloseIdleConnections()
		pulse := time.NewTicker(pulseInterval)
		defer pulse.Stop()
		defer done.Stop()

		var consecutiveTunnelErrors int

		for {
			select {
			case <-done.Chan:
				return
			case <-ctx.Done():
				return
			case <-pulse.C:
				terminal.Debugf("Sending remote builder heartbeat pulse to %s...\n", heartbeatUrl)
				err := sendHeartbeat()
				if err != nil {
					if errors.Is(err, agent.ErrTunnelUnavailable) {
						consecutiveTunnelErrors++
					}

					wglessSuggestion := ""
					if consecutiveTunnelErrors >= 3 {
						wglessSuggestion = "(Your wireguard tunnel seems broken. Retry your deployment with `fly deploy --wg=false`)"
					}

					terminal.Debugf("Remote builder heartbeat pulse failed: %v%s\n", err, wglessSuggestion)
				} else {
					consecutiveTunnelErrors = 0
				}
			}
		}
	}()

	return &done, nil
}

func getHeartbeatUrl(dockerClient *dockerclient.Client) (string, error) {
	return builderAPIURL(dockerClient.DaemonHost(), "/flyio/v1/extendDeadline")
}

func (s *StopSignal) Stop() {
	if s == nil {
		return
	}
	s.once.Do(func() {
		close(s.Chan)
	})
}

func WithProvisioner(provisioner *Provisioner) func(resolver *Resolver) {
	return func(resolver *Resolver) {
		resolver.provisioner = provisioner
	}
}

// WithDockerfileMaterializer shares one lazy remote Dockerfile snapshot across resolvers.
func WithDockerfileMaterializer(materializer *DockerfileMaterializer) func(resolver *Resolver) {
	return func(resolver *Resolver) {
		resolver.dockerfileMaterializer = materializer
	}
}

// DepotFallback keeps transport retries on the same Docker build once an
// automatic Depot build falls back to Docker.
type DepotFallback struct {
	dockerOptions *ImageOptions
}

func (f *DepotFallback) usingDocker() bool {
	return f != nil && f.dockerOptions != nil
}

func WithDepotFallback(fallback *DepotFallback) func(resolver *Resolver) {
	return func(resolver *Resolver) {
		resolver.depotFallback = fallback
	}
}

func NewResolver(
	daemonType DockerDaemonType, apiClient flyutil.Client, appName string, iostreams *iostreams.IOStreams,
	connectOverWireguard bool, session *BuilderSession,
	opts ...func(resolver *Resolver),
) *Resolver {
	if session == nil {
		session = new(BuilderSession)
	}
	resolver := &Resolver{
		appName:              appName,
		apiClient:            apiClient,
		heartbeatFn:          heartbeat,
		replacement:          session.replacement,
		connectOverWireguard: connectOverWireguard,
	}

	for _, opt := range opts {
		opt(resolver)
	}

	resolver.dockerFactory = newDockerClientFactory(daemonType, apiClient, appName, iostreams, connectOverWireguard, session, resolver.depotFallback)

	return resolver
}

// UsedWireguard reports whether the resolver went to an org builder over
// WireGuard. Local, Depot, BuildKit and managed builders never do.
func (r *Resolver) UsedWireguard() bool {
	return r.dockerFactory.usedWireguard
}

type imageBuilder interface {
	Name() string
	Run(ctx context.Context, dockerFactory *dockerClientFactory, streams *iostreams.IOStreams, opts ImageOptions, build *build) (*DeploymentImage, string, error)
}

type dockerfileConsumer interface {
	usesDockerfile()
}

func runImageBuilder(ctx context.Context, strategy imageBuilder, dockerFactory *dockerClientFactory, streams *iostreams.IOStreams, opts ImageOptions, build *build, materializer *DockerfileMaterializer) (*DeploymentImage, string, error) {
	if _, ok := strategy.(dockerfileConsumer); ok {
		path, err := materializer.materialize(ctx, opts.DockerfilePath)
		if err != nil {
			return nil, "", err
		}

		opts.DockerfilePath = path
	}

	return strategy.Run(ctx, dockerFactory, streams, opts, build)
}

type imageResolver interface {
	Name() string
	Run(ctx context.Context, dockerFactory *dockerClientFactory, streams *iostreams.IOStreams, opts RefOptions, build *build) (*DeploymentImage, string, error)
}
