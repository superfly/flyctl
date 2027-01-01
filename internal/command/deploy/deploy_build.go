package deploy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/distribution/reference"
	"github.com/dustin/go-humanize"
	"github.com/opencontainers/go-digest"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/gql"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/build/imgsrc"
	"github.com/superfly/flyctl/internal/cmdutil"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/dockerfileurl"
	"github.com/superfly/flyctl/internal/env"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/launchdarkly"
	"github.com/superfly/flyctl/internal/metrics"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/terminal"
	"go.opentelemetry.io/otel/attribute"
)

func multipleDockerfile(ctx context.Context, appConfig *appconfig.Config) error {
	if len(appConfig.BuildStrategies()) == 0 {
		// fly.toml doesn't know anything about building this image.
		return nil
	}

	found := imgsrc.ResolveDockerfile(state.WorkingDirectory(ctx))
	if found == "" {
		// No Dockerfile in the directory.
		return nil
	}

	config, _ := resolveDockerfilePath(ctx, appConfig)
	if config == "" {
		// No Dockerfile in fly.toml.
		return nil
	}

	if found != config {
		return fmt.Errorf("ignoring %s, and using %s (from %s)", found, dockerfileurl.ForDisplay(config), appConfig.ConfigFilePath())
	}

	return nil
}

// determineImage picks the deployment strategy, builds the image and returns a
// DeploymentImage struct
func determineImage(ctx context.Context, app *flaps.App, appConfig *appconfig.Config, source composeSource, useWG bool, builders *imgsrc.BuilderSession, dockerfileMaterializer *imgsrc.DockerfileMaterializer, depotFallback *imgsrc.DepotFallback, depotProgress *imgsrc.DepotProgress) (img *imgsrc.DeploymentImage, usedWireguard bool, err error) {
	ctx, span := tracing.GetTracer().Start(ctx, "determine_image")
	defer span.End()

	span.SetAttributes(attribute.Bool("builder.using_wireguard", useWG))

	ldClient := launchdarkly.ClientFromContext(ctx)
	depotBool := ldClient.GetFeatureFlagValue("use-depot-for-builds", true).(bool)
	useManagedBuilder := ldClient.ManagedBuilderEnabled()

	switch flag.GetString(ctx, "depot") {
	case "", "true":
		depotBool = true
	case "false":
		depotBool = false
	case "auto":
	default:
		return nil, false, fmt.Errorf("invalid value for the 'depot' flag. must be 'auto', 'true', or 'false'")
	}

	switch flag.GetString(ctx, "builder-pool") {
	case "", "true":
		span.AddEvent("opt-in builder-pool")
		useManagedBuilder = true
	case "false":
		useManagedBuilder = false
	case "auto":
		// nothing
	default:
		return nil, false, fmt.Errorf("invalid value for the 'builder-pool' flag. must be 'auto', 'true', or 'false'")
	}

	if source.image != "" {
		// Compose images are registry references. ResolveReference could
		// substitute and push a same-named local Docker image.
		if flag.GetBool(ctx, "push") {
			return nil, false, errors.New("no Compose service to build and push. Specify a build or omit --push")
		}
		if flag.GetBuildOnly(ctx) {
			fmt.Fprintln(iostreams.FromContext(ctx).ErrOut, "All Compose services use prebuilt images. Nothing to build.")
		}

		warnTaggedDigest(ctx, flyutil.ClientFromContext(ctx), appConfig.AppName, source.image)

		return &imgsrc.DeploymentImage{ID: source.image, Tag: source.image, ExplicitPin: strings.Contains(source.image, "@")}, false, nil
	}

	tb := render.NewTextBlock(ctx, "Building image")
	daemonType := imgsrc.NewDockerDaemonType(
		!flag.GetRemoteOnly(ctx),
		!flag.GetLocalOnly(ctx),
		env.IsCI(),
		depotBool,
		flag.GetBool(ctx, "nixpacks"),
		useManagedBuilder,
	)

	client := flyutil.ClientFromContext(ctx)
	uiexClient := uiexutil.ClientFromContext(ctx)
	io := iostreams.FromContext(ctx)

	span.SetAttributes(attribute.String("daemon_type", daemonType.String()))

	if err := multipleDockerfile(ctx, appConfig); err != nil {
		span.AddEvent("found multiple dockerfiles")
		terminal.Warnf("%s", err.Error())
	}

	org, err := uiexClient.GetOrganization(ctx, app.Organization.Slug)
	if err != nil {
		tracing.RecordError(ctx, span, err, "failed to get organization")
		return nil, false, command.WithLookupTimeout(ctx, "organization", err)
	}

	var provisioner *imgsrc.Provisioner
	buildkitAddr := flag.GetBuildkitAddr(ctx)
	buildkitImage := flag.GetBuildkitImage(ctx)
	if flag.GetBool(ctx, "buildkit") && buildkitImage == "" && buildkitAddr == "" {
		buildkitImage = imgsrc.DefaultBuildkitImage
	}
	if buildkitAddr != "" || buildkitImage != "" {
		provisioner = imgsrc.NewBuildkitProvisioner(org, buildkitAddr, buildkitImage)
	} else {
		provisioner = imgsrc.NewProvisionerUiexOrg(org)
	}
	resolver := imgsrc.NewResolver(
		daemonType, client, appConfig.AppName, io,
		useWG, builders,
		imgsrc.WithProvisioner(provisioner),
		imgsrc.WithDockerfileMaterializer(dockerfileMaterializer),
		imgsrc.WithDepotFallback(depotFallback),
	)
	defer func() { usedWireguard = resolver.UsedWireguard() }()

	var imageRef string
	if imageRef, err = fetchImageRef(ctx, appConfig); err != nil {
		tracing.RecordError(ctx, span, err, "failed to fetch image ref")

		return
	}

	// we're using a pre-built Docker image
	if imageRef != "" {
		opts := imgsrc.RefOptions{
			AppName:    appConfig.AppName,
			WorkingDir: state.WorkingDirectory(ctx),
			Publish:    flag.GetBool(ctx, "push") || !flag.GetBuildOnly(ctx),
			ImageRef:   imageRef,
			ImageLabel: flag.GetString(ctx, "image-label"),
		}

		span.SetAttributes(opts.ToSpanAttributes()...)
		img, err = resolver.ResolveReference(ctx, io, opts)
		if err != nil {
			tracing.RecordError(ctx, span, err, "failed to resolve reference for prebuilt docker image")
			if os.Getenv("DEPLOY_TRIGGER") == "" || imgsrc.IsRegistryBlobTransportError(err) {
				return
			}

			// Local Docker can fail before the remote resolver checks the fallback reference.
			if refErr := imgsrc.ValidateRemoteImageReference(imageRef); refErr != nil {
				return nil, false, refErr
			}
			img = &imgsrc.DeploymentImage{
				ID:          imageRef,
				Tag:         imageRef,
				ExplicitPin: strings.Contains(imageRef, "@"),
			}
			terminal.Debugf("Failed to resolve reference for prebuilt docker image, using imageRef %s: %v\n", img.String(), err)
			err = nil
			client = nil // Do not retry image resolution on the triggered deploy fallback.
		}

		warnTaggedDigest(ctx, client, appConfig.AppName, imageRef)

		span.AddEvent("using pre-built docker image")

		return
	}

	span.AddEvent("building from source")

	opts, err := validateImageInputs(ctx, appConfig, source)
	if err != nil {
		tracing.RecordError(ctx, span, err, "failed to validate image inputs")
		return nil, false, err
	}

	span.SetAttributes(opts.ToSpanAttributes()...)

	// finally, build the image
	heartbeat, err := resolver.StartHeartbeat(ctx)
	if err != nil {
		metrics.SendNoData(ctx, "remote_builder_failure")
		tracing.RecordError(ctx, span, err, "failed to start heartbeat")

		return nil, false, err
	}
	defer heartbeat.Stop()

	metrics.Started(ctx, "remote_build_image")
	sendDurationMetrics := metrics.StartTiming(ctx, "remote_build_image/duration")

	opts.DepotProgress = depotProgress
	if img, err = resolver.BuildImage(ctx, io, opts); err == nil && img == nil {
		err = errors.New("no image specified")
		tracing.RecordError(ctx, span, err, "no image specified")
	} else if err != nil {
		tracing.RecordError(ctx, span, err, "failed to build image")
	}
	metrics.Status(ctx, "remote_build_image", err == nil)
	if err == nil {
		sendDurationMetrics()
	}

	if err == nil {
		tb.Printf("image: %s\n", img.Tag)
		tb.Printf("image size: %s\n", humanize.Bytes(uint64(img.Size)))
		if !opts.Publish {
			// --build-only leaves the image on the builder, so a later
			// `fly deploy --image` of this tag finds nothing in the registry.
			terminal.Warnf("%s was built but not pushed to the registry; add --push to deploy it later with --image\n", img.Tag)
		}
	}

	return
}

// resolveDockerfilePath returns HTTP(S) URLs from app config unchanged and
// makes local Dockerfile paths absolute.
func resolveDockerfilePath(ctx context.Context, appConfig *appconfig.Config) (path string, err error) {
	if path = appConfig.Dockerfile(); path != "" {
		if dockerfileurl.IsURL(path) {
			return path, nil
		}
		if dockerfileurl.LooksLikeURL(path) {
			return "", errors.New("invalid Dockerfile URL")
		}

		path = filepath.Join(filepath.Dir(appConfig.ConfigFilePath()), path)

		return filepath.Abs(path)
	}

	path = flag.GetString(ctx, "dockerfile")
	if path == "" {
		return path, nil
	}

	return filepath.Abs(path)
}

// resolveIgnorefilePath returns the absolute path to the Dockerfile
// if one was specified in the app config or a command line argument
func resolveIgnorefilePath(ctx context.Context, appConfig *appconfig.Config) (path string, err error) {
	defer func() {
		if err == nil && path != "" {
			path, err = filepath.Abs(path)
		}
	}()

	if path = appConfig.Ignorefile(); path != "" {
		path = filepath.Join(filepath.Dir(appConfig.ConfigFilePath()), path)
	} else {
		path = flag.GetString(ctx, "ignorefile")
	}

	return
}

func mergeBuildArgs(ctx context.Context, args map[string]string) (map[string]string, error) {
	if args == nil {
		args = make(map[string]string)
	}

	// set additional Docker build args from the command line, overriding similar ones from the config
	cliBuildArgs, err := cmdutil.ParseKVStringsToMap(flag.GetStringArray(ctx, "build-arg"))
	if err != nil {
		return nil, fmt.Errorf("invalid build args: %w", err)
	}

	maps.Copy(args, cliBuildArgs)

	return args, nil
}

func warnTaggedDigest(ctx context.Context, client flyutil.Client, appName, imageRef string) {
	ref, _ := reference.ParseNormalizedNamed(imageRef)
	tagged, hasTag := ref.(reference.Tagged)
	pinned, hasDigest := ref.(reference.Digested)
	if !hasTag || !hasDigest {
		return
	}

	out := iostreams.FromContext(ctx).ErrOut
	pin := pinned.Digest()
	if client != nil && !flag.GetBuildOnly(ctx) && imageConfigsDiffer(ctx, client, appName, ref.Name(), tagged.Tag(), pin) {
		fmt.Fprintf(out, "Warning: Fly returned different images for tag %q and digest %s. These results may be cached. The digest takes precedence. Update it to upgrade.\n", tagged.Tag(), pin)
		return
	}
	fmt.Fprintf(out, "Warning: This image is pinned to %s. Changing the tag alone won't update it. Machines may still show the tag %q. To upgrade, update the digest too.\n", pin, tagged.Tag())
}

// Compare the selected platform configs, since an index and its child have
// different manifest digests. A cached match cannot rule out a moved tag.
func imageConfigsDiffer(ctx context.Context, client flyutil.Client, appName, repo, tag string, pin digest.Digest) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	result, err := gql.CompareImageConfigs(ctx, client.GenqClient(), appName, repo+":"+tag, repo+"@"+pin.String())
	if err != nil {
		return false
	}
	a, b := digest.Digest(result.App.Tag.ConfigDigest), digest.Digest(result.App.Pin.ConfigDigest)

	return a.Validate() == nil && b.Validate() == nil && a != b
}

func fetchImageRef(ctx context.Context, cfg *appconfig.Config) (ref string, err error) {
	if ref = flag.GetString(ctx, "image"); ref != "" {
		return
	}

	if cfg != nil && cfg.Build != nil {
		if ref = cfg.Build.Image; ref != "" {
			return
		}
	}

	return ref, nil
}

// configForImage names the --image value in a copy of a config that already sets
// an image. Otherwise the release stores the old one and later deploys restore it.
func configForImage(ctx context.Context, cfg *appconfig.Config, img *imgsrc.DeploymentImage) *appconfig.Config {
	ref := flag.GetString(ctx, "image")
	if ref == "" || cfg.Build == nil || cfg.Build.Image == "" || cfg.Build.Image == ref {
		return cfg
	}
	// The other Machines still run the image in the config.
	for _, name := range []string{"process-groups", "regions", "exclude-regions", "only-machines", "exclude-machines"} {
		if len(flag.GetNonEmptyStringSlice(ctx, name)) > 0 {
			return cfg
		}
	}
	// An image from local Docker can only be deployed again as pushed.
	if img.PushedLocalImage {
		ref = cmp.Or(img.ImagePin(), img.Tag)
	}
	updated, build := *cfg, *cfg.Build
	build.Image = ref
	updated.Build = &build

	return &updated
}

// validateImageInputs resolves source build options before starting a builder.
func validateImageInputs(ctx context.Context, appConfig *appconfig.Config, source composeSource) (opts imgsrc.ImageOptions, err error) {
	ctx, span := tracing.GetTracer().Start(ctx, "validate_image_inputs")
	defer span.End()
	build := appConfig.Build
	if build == nil {
		build = new(appconfig.Build)
	}
	opts = imgsrc.ImageOptions{
		AppName:              appConfig.AppName,
		WorkingDir:           state.WorkingDirectory(ctx),
		Publish:              flag.GetBool(ctx, "push") || !flag.GetBuildOnly(ctx),
		ImageLabel:           flag.GetString(ctx, "image-label"),
		NoCache:              flag.GetBool(ctx, "no-cache"),
		BuiltIn:              build.Builtin,
		BuiltInSettings:      build.Settings,
		Builder:              build.Builder,
		Buildpacks:           build.Buildpacks,
		BuildpacksDockerHost: flag.GetString(ctx, flag.BuildpacksDockerHost),
		BuildpacksVolumes:    flag.GetStringSlice(ctx, flag.BuildpacksVolume),
	}

	if appConfig.Experimental != nil && appConfig.Experimental.LazyLoadImages {
		terminal.Warnf("[experimental] lazy_load_images is no longer supported (the overlaybd platform feature was removed May 2025). Remove it from fly.toml.\n")
	}

	// Determine compression based on CLI flags, then app config, then LaunchDarkly, then default to gzip
	opts.Compression, opts.CompressionLevel = appConfig.DetermineCompression(ctx)

	// flyctl supports key=value form while Docker supports id=key,src=/path/to/secret form.
	// https://docs.docker.com/engine/reference/commandline/buildx_build/#secret
	cliBuildSecrets, err := cmdutil.ParseKVStringsToMap(flag.GetStringArray(ctx, "build-secret"))
	if err != nil {
		tracing.RecordError(ctx, span, err, "failed to generate cliBuildSecrets")

		return
	}

	if cliBuildSecrets != nil {
		opts.BuildSecrets = cliBuildSecrets
	}

	arrLabels := flag.GetStringArray(ctx, "label")
	labels, err := cmdutil.ParseKVStringsToMap(arrLabels)
	if err != nil {
		tracing.RecordError(ctx, span, err, "failed to parse labels")

		return
	}
	if env.IS_GH_ACTION() {
		labels["GH_SHA"] = env.GitCommitSHA()
		labels["GH_ACTION_NAME"] = env.GitActionName()
		labels["GH_REPO"] = env.GitRepoAndOwner()
		labels["GH_EVENT_NAME"] = env.GitActionEventName()
	}
	if labels != nil {
		opts.Label = labels
	}

	// Build overrides and Compose defaults must not change the release config.
	if opts.BuildArgs, err = mergeBuildArgs(ctx, maps.Clone(build.Args)); err != nil {
		tracing.RecordError(ctx, span, err, "failed to merge build args")

		return
	}

	if source.contextDir != "" {
		opts.WorkingDir = source.contextDir
		opts.DockerfilePath = source.dockerfile
	} else if opts.DockerfilePath, err = resolveDockerfilePath(ctx, appConfig); err != nil {
		tracing.RecordError(ctx, span, err, "failed to resolveDockerfilePath")

		return
	}

	if opts.IgnorefilePath, err = resolveIgnorefilePath(ctx, appConfig); err != nil {
		tracing.RecordError(ctx, span, err, "failed to resolveIgnorefilePath")

		return
	}

	if target := appConfig.DockerBuildTarget(); target != "" {
		opts.Target = target
	} else if target := flag.GetString(ctx, "build-target"); target != "" {
		opts.Target = target
	}
	if source.contextDir != "" {
		source.applyBuildDefaults(ctx, &opts)
	}

	return opts, nil
}
