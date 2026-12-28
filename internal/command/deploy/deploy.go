package deploy

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/logrusorgru/aurora"
	"github.com/spf13/cobra"
	"github.com/superfly/client-signals/go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/build/imgsrc"
	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/cmdutil"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/deploycontext"
	"github.com/superfly/flyctl/internal/command/ips"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/ctrlc"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/validation"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/launchdarkly"
	"github.com/superfly/flyctl/internal/machinelimit"
	"github.com/superfly/flyctl/internal/metrics"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/requestauth"
	"github.com/superfly/flyctl/internal/sentry"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/iostreams"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

var defaultMaxConcurrent = 8

var CommonFlags = flag.Set{
	flag.Image(),
	flag.Now(),
	flag.RemoteOnly(false),
	flag.LocalOnly(),
	flag.Push(),
	flag.Wireguard(),
	flag.HttpsFailover(),
	flag.Detach(),
	flag.Strategy(),
	flag.Dockerfile(),
	flag.Ignorefile(),
	flag.ImageLabel(),
	flag.BuildArg(),
	flag.BuildSecret(),
	flag.BuildTarget(),
	flag.BuildContextWarnSize(),
	flag.NoCache(),
	flag.Depot(),
	flag.DepotScope(),
	flag.Nixpacks(),
	flag.BuildkitAddr(),
	flag.BuildkitImage(),
	flag.Buildkit(),
	flag.BuildOnly(),
	flag.BpDockerHost(),
	flag.BpVolume(),
	flag.RecreateBuilder(),
	flag.Yes(),
	flag.VMSizeFlags,
	flag.Env(),
	flag.String{
		Name:        "wait-timeout",
		Description: "Time duration to wait for individual machines to transition states and become healthy.",
		Default:     DefaultWaitTimeout.String(),
	},
	flag.String{
		Name: "bluegreen-proxy-wait",
		Description: "With the bluegreen strategy, time duration to wait for fly-proxy to see a change," +
			" once before cordoning the old machines and once before stopping them. Use 'none' to disable.",
		Default: DefaultBluegreenProxyWait.String(),
	},
	flag.String{
		Name:        "release-command-timeout",
		Description: "Time duration to wait for a release command finish running, or 'none' to disable.",
		Default:     DefaultReleaseCommandTimeout.String(),
	},
	flag.String{
		Name: "lease-timeout",
		Description: "Time duration to lease individual machines while running deployment." +
			" All machines are leased at the beginning and released at the end." +
			"The lease is refreshed periodically for this same time, which is why it is short." +
			"flyctl releases leases in most cases.",
		Default: DefaultLeaseTtl.String(),
	},
	flag.Bool{
		Name:        "force-machines",
		Description: "Use the Apps v2 platform built with Machines",
		Default:     false,
		Hidden:      true,
	},
	flag.Bool{
		Name:        "ha",
		Description: "Create spare machines that increases app availability",
		Default:     true,
	},
	flag.Bool{
		Name:        "smoke-checks",
		Description: "Perform smoke checks during deployment",
		Default:     true,
	},
	flag.Bool{
		Name:        "dns-checks",
		Description: "Perform DNS checks during deployment",
		Default:     true,
	},
	flag.Float64{
		Name:        "max-unavailable",
		Description: "Max number of unavailable machines during rolling updates. A number between 0 and 1 means percent of total machines",
		Default:     DefaultMaxUnavailable,
	},
	flag.Bool{
		Name:        "no-public-ips",
		Description: "Do not allocate any new public IP addresses",
	},
	flag.Bool{
		Name:        "flycast",
		Description: "Allocate a private IPv6 addresses",
	},
	flag.StringArray{
		Name:        "file-local",
		Description: "Set of files in the form of /path/inside/machine=<local/path> pairs. Can be specified multiple times.",
	},
	flag.StringArray{
		Name:        "file-literal",
		Description: "Set of literals in the form of /path/inside/machine=VALUE pairs where VALUE is the content. Can be specified multiple times.",
	},
	flag.StringArray{
		Name:        "file-secret",
		Description: "Set of secrets in the form of /path/inside/machine=SECRET pairs where SECRET is the name of an app secret containing base64-encoded file contents. Can be specified multiple times.",
	},
	flag.String{
		Name:        "primary-region",
		Description: "Override primary region in fly.toml configuration.",
	},
	flag.StringSlice{
		Name:        "regions",
		Aliases:     []string{"only-regions"},
		Description: "Deploy to machines only in these regions. Multiple regions can be specified with comma separated values or by providing the flag multiple times.",
	},
	flag.StringSlice{
		Name:        "exclude-regions",
		Description: "Deploy to all machines except machines in these regions. Multiple regions can be specified with comma separated values or by providing the flag multiple times.",
	},
	flag.StringSlice{
		Name:        "only-machines",
		Description: "Deploy to machines only with these IDs. Multiple IDs can be specified with comma separated values or by providing the flag multiple times.",
	},
	flag.StringSlice{
		Name:        "exclude-machines",
		Description: "Deploy to all machines except machines with these IDs. Multiple IDs can be specified with comma separated values or by providing the flag multiple times.",
	},
	flag.StringSlice{
		Name:        "process-groups",
		Description: "Deploy to machines only in these process groups",
	},
	flag.StringArray{
		Name:        "label",
		Description: "Add custom metadata to an image via docker labels",
	},
	flag.Int{
		Name:        "max-concurrent",
		Description: "Maximum number of machines to operate on concurrently.",
		Default:     defaultMaxConcurrent,
	},
	flag.Int{
		Name:        "immediate-max-concurrent",
		Description: "Maximum number of machines to update concurrently when using the immediate deployment strategy.",
		Default:     defaultMaxConcurrent,
		Hidden:      true,
	},
	flag.Int{
		Name:        "volume-initial-size",
		Description: "The initial size in GB for volumes created on first deploy",
	},
	flag.String{
		Name:        "signal",
		Shorthand:   "s",
		Description: "Override each Machine's configured stop signal for the bluegreen strategy (SIGINT if none is configured)",
	},
	flag.String{
		Name:        "deploy-retries",
		Description: "Number of times to retry a deployment if it fails",
		Default:     "auto",
	},
	flag.String{
		Name:        "builder-pool",
		Default:     "auto",
		NoOptDefVal: "true",
		Description: "Experimental: Use pooled builder from Fly.io",
		Hidden:      true,
	},
	flag.Compression(),
	flag.CompressionLevel(),
}

type Command struct {
	*cobra.Command
}

func New() *Command {
	const (
		long = `Build an image for an existing app, or use a prebuilt one, and roll it out
to the app's Fly Machines. The app comes from --app, FLY_APP or the app
field in fly.toml; pass a directory as the argument to deploy from there
instead of the working directory. ` + "`fly deploy`" + ` doesn't create apps: use
` + "`fly launch`" + ` for a new one. With no fly.toml, pass --app or set FLY_APP and
the deploy uses the app's current deployed configuration.

The image comes from --image or the image setting in [build]; otherwise
flyctl builds the source directory on a remote builder or with local Docker.
--build-only stops after the build. If a release_command is configured, it
runs first and a failure aborts the deploy. Machines are then updated with
the [deploy] strategy, rolling by default.

On an app's first deploy with services, flyctl allocates public IP
addresses. If the services need a dedicated IPv4, which is billed, you're
asked first; without a terminal none is allocated and the commands to add
them are printed. You're also asked before replacing a Machine that has a
volume when fly.toml has no [mounts] for its process group; pass --yes to
skip that question, and without a terminal --yes is required. A [mounts]
source that names a different volume than the Machine's stops the deploy,
even with --yes.

If your primary region is deprecated, flyctl may ask whether to try
creating new Machines or volumes there. With --yes or without a terminal,
it skips the prompt. If eligibility is uncertain during a process group
rename, flyctl can create a stopped Machine before removing the old one.
This needs room for both Machines. For larger changes, deploy new groups
first with --process-groups if both groups can run together.

To disable colorized output and show full Docker build output, set the
environment variable NO_COLOR=1.`
		short = "Deploy an app"
	)

	cmd := &Command{}
	cmd.Command = command.New("deploy [WORKING_DIRECTORY]", short, long, cmd.run,
		command.RequireSession,
		command.ChangeWorkingDirectoryToFirstArgIfPresent,
		command.RequireAppName,
	)
	cmd.Args = cobra.MaximumNArgs(1)

	flag.Add(cmd.Command,
		CommonFlags,
		flag.App(),
		flag.AppConfig(),
		flag.Bool{
			Name:        "rollback",
			Description: "Record a redeploy of a previous release image as a rollback (requires --image).",
		},
		// Not in CommonFlags because it's not relevant to a first deploy
		flag.Bool{
			Name:        "update-only",
			Description: "Do not create Machines for new process groups. To remove the last Fly Launch Machine, use fly scale count instead.",
			Default:     false,
		},
		flag.Bool{
			Name:        "skip-release-command",
			Description: "Do not run the release command during deployment.",
			Default:     false,
		},
		flag.String{
			Name:        "export-manifest",
			Description: "Specify a file to export the deployment configuration to a deploy manifest file, or '-' to print to stdout.",
			Hidden:      true,
		},
		flag.String{
			Name:        "from-manifest",
			Description: "Path to a deploy manifest file to use for deployment.",
			Hidden:      true,
		},
	)

	// --now comes with CommonFlags for fly launch, where it deploys right
	// away. Deploy doesn't read it.
	_ = cmd.Flags().MarkDeprecated("now", "it is ignored by fly deploy; use --yes to skip confirmations")

	return cmd
}

func (cmd *Command) run(ctx context.Context) (err error) {
	io := iostreams.FromContext(ctx)
	appName := appconfig.NameFromContext(ctx)

	hook := ctrlc.Hook(func() {
		metrics.FlushMetrics(ctx)
	})

	defer hook.Done()

	tp, err := tracing.InitTraceProvider(ctx, appName)
	if err != nil {
		fmt.Fprintf(io.ErrOut, "failed to initialize tracing library: =%v", err)

		return err
	}

	defer func() {
		shutdownCtx, cancel := context.WithTimeoutCause(context.Background(), 500*time.Millisecond, fmt.Errorf("flushing deployment traces: %w", context.DeadlineExceeded))
		defer cancel()
		tp.Shutdown(shutdownCtx)
	}()

	ctx = tracing.WithDeployTrace(ctx)
	operation := "cmd.deploy"
	rollback := flag.GetBool(ctx, "rollback")
	if rollback {
		operation = "cmd.deploy.rollback"
	}
	ctx, span := tracing.CMDSpan(ctx, operation,
		trace.WithAttributes(attribute.Bool("deploy.build_only", flag.GetBuildOnly(ctx))),
	)
	defer span.End()

	defer func() {
		if err != nil {
			tracing.RecordError(ctx, span, err, "error deploying")
		}
	}()

	if err := validation.ValidateCompressionFlag(flag.GetString(ctx, "compression")); err != nil {
		return err
	}

	if err := validation.ValidateCompressionLevelFlag(flag.GetInt(ctx, "compression-level")); err != nil {
		return err
	}

	if rollback && (flag.GetString(ctx, "image") == "" || flag.GetBuildOnly(ctx) ||
		flag.GetString(ctx, "from-manifest") != "" || flag.GetString(ctx, "export-manifest") != "") {
		return fmt.Errorf("--rollback requires --image and a deployment")
	}

	var manifestPath = flag.GetString(ctx, "from-manifest")

	switch {
	case manifestPath == "-":
		manifest, err := manifestFromReader(io.In)
		if err != nil {
			return err
		}

		return deployFromManifest(ctx, manifest)
	case manifestPath != "":
		manifest, err := manifestFromFile(manifestPath)
		if err != nil {
			return err
		}

		return deployFromManifest(ctx, manifest)
	}

	appConfig, err := determineAppConfig(ctx)
	if err != nil {
		return err
	}

	var gpuKinds, cpuKinds []string
	for _, compute := range appConfig.Compute {
		if compute != nil && compute.MachineGuest != nil {
			gpuKinds = append(gpuKinds, compute.GPUKind)
			cpuKinds = append(cpuKinds, compute.CPUKind)
		}
	}

	span.SetAttributes(attribute.StringSlice("gpu.kinds", gpuKinds))
	span.SetAttributes(attribute.StringSlice("cpu.kinds", cpuKinds))

	err = deployWithConfig(ctx, appConfig, 0, flag.GetYes(ctx), flapsutil.GetInitialApp)

	return err
}

func DeployWithConfig(ctx context.Context, appConfig *appconfig.Config, userID int, forceYes bool) (err error) {
	return deployWithConfig(ctx, appConfig, userID, forceYes, flapsutil.ClientFromContext(ctx).GetApp)
}

func deployWithConfig(ctx context.Context, appConfig *appconfig.Config, userID int, forceYes bool, getApp func(context.Context, string) (*flaps.App, error)) (err error) {
	io := iostreams.FromContext(ctx)
	appName := appconfig.NameFromContext(ctx)
	app, err := getApp(tracing.WithHTTPAttemptCounter(ctx), appName)
	if err != nil {
		return command.WithLookupTimeout(ctx, "app", command.AppLookupError(ctx, appName, err))
	}

	ctx = requestauth.WithOrganizations(ctx, uint64(app.Organization.InternalNumericID))
	recordDeployIdentity(ctx, app)

	// Start the feature flag client, if we haven't already
	if launchdarkly.ClientFromContext(ctx) == nil {
		ffClient, err := launchdarkly.NewClient(ctx, launchdarkly.UserInfo{
			OrganizationID: fmt.Sprint(app.Organization.InternalNumericID),
			UserID:         userID,
		})
		if err != nil {
			return fmt.Errorf("could not create feature flag client: %w", err)
		}
		ctx = launchdarkly.NewContextWithClient(ctx, ffClient)
	}

	for env, value := range appConfig.Env {
		if shouldWarnAboutEnv(env, value) {
			warning := fmt.Sprintf("%s %s may be a potentially sensitive environment variable. Consider setting it as a secret, and removing it from the [env] section: https://docs.fly.io/apps/secrets\n", aurora.Yellow("WARN"), env)
			fmt.Fprintln(io.ErrOut, warning)
		}
	}

	img, err := prepareDeploymentImage(ctx, app, appConfig)
	if err != nil {
		return fmt.Errorf("failed to fetch an image or build from source: %w", err)
	}

	if flag.GetBuildOnly(ctx) {
		return nil
	}
	// The post-push visibility check can return success after cancellation.
	if err := ctx.Err(); err != nil {
		return err
	}

	colorize := io.ColorScheme()
	fmt.Fprintf(io.Out, "\nWatch your deployment at %s\n\n", colorize.Purple(fmt.Sprintf("https://fly.io/apps/%s/monitoring", appName)))
	if err := deployToMachines(ctx, appConfig, app, img); err != nil {
		return machinelimit.WithRequestLink(ctx, err, app.Organization.Slug)
	}

	machinelimit.Warn(ctx, app.Organization.Slug)

	return nil
}

func prepareDeploymentImage(ctx context.Context, app *flaps.App, appConfig *appconfig.Config) (*imgsrc.DeploymentImage, error) {
	// Resolve the source once so a builder retry cannot switch release images.
	source, err := selectComposeSource(ctx, appConfig)
	if err != nil {
		return nil, err
	}

	span := trace.SpanFromContext(ctx)
	httpFailover := flag.GetHTTPSFailover(ctx)
	usingWireguard := flag.GetWireguard(ctx)
	recreateBuilder := flag.GetRecreateBuilder(ctx)

	// Fetch an image ref or build from source to get the final image reference to deploy
	dockerfileMaterializer := imgsrc.NewDockerfileMaterializer()
	var depotProgress imgsrc.DepotProgress
	var depotFallback *imgsrc.DepotFallback
	if flag.GetString(ctx, "depot") == "auto" {
		depotFallback = new(imgsrc.DepotFallback)
	}
	img, usedWireguard, err := determineImage(ctx, app, appConfig, source, usingWireguard, recreateBuilder, dockerfileMaterializer, depotFallback, &depotProgress)
	if err != nil && ctx.Err() != nil {
		// BuildKit's cancellation error may not wrap context.Canceled. Keep
		// the CLI's cancellation exit behavior without attempting another build.
		err = ctx.Err()
		recordBuilderFailover(span, usedWireguard, httpFailover, false, false, "none", err)
	} else if err != nil {
		noBuilder := strings.Contains(err.Error(), "Could not find App")
		recreateBuilder = recreateBuilder || noBuilder
		// Failing over to HTTPS only helps a build that went to its builder over
		// WireGuard; any other build would just run again unchanged.
		retryable := canRetryBuild(ctx, err)
		if retryable && (noBuilder || (usedWireguard && httpFailover)) {
			span.SetAttributes(attribute.String("builder.failover_error", err.Error()))
			// A private BuildKit builder has no HTTPS endpoint. Keep its
			// tunnel when retrying a missing app, even before a dial.
			privateBuildkit := flag.GetBuildkitAddr(ctx) == "" && (flag.GetBool(ctx, "buildkit") || flag.GetBuildkitImage(ctx) != "")
			retryWG := noBuilder && usingWireguard && privateBuildkit
			if !retryWG {
				span.AddEvent("using http failover")
			}
			wireguardErr := err
			img, _, err = determineImage(ctx, app, appConfig, source, retryWG, recreateBuilder, dockerfileMaterializer, depotFallback, &depotProgress)
			mode := "https"
			if retryWG {
				mode = "wireguard"
			}
			recordBuilderFailover(span, usedWireguard, httpFailover, retryable, noBuilder, mode, err)
			if !noBuilder {
				err = httpsFailoverError(wireguardErr, err)
			}
		} else {
			recordBuilderFailover(span, usedWireguard, httpFailover, retryable, noBuilder, "none", err)
		}
	}
	if cleanupErr := dockerfileMaterializer.Close(); cleanupErr != nil {
		err = errors.Join(err, cleanupErr)
	}

	return img, err
}

// Join the final probe and the retry on the enclosing deploy trace. A
// requested transport does not imply that a retry reached the builder.
func recordBuilderFailover(span trace.Span, usedWG, enabled, retryable, missing bool, mode string, err error) {
	if !span.IsRecording() {
		return
	}
	outcome := "succeeded"
	switch {
	case mode == "none":
		outcome = "skipped"
	case mode == "https" && imgsrc.IsBuilderHTTPSUnsupported(err):
		outcome = "https_unsupported"
	case err != nil:
		outcome = "failed"
	}
	span.AddEvent("builder.failover", trace.WithAttributes(
		attribute.Bool("builder.failover.used_wireguard", usedWG),
		attribute.Bool("builder.failover.https_enabled", enabled),
		attribute.Bool("builder.failover.retryable", retryable),
		attribute.Bool("builder.failover.missing_builder", missing),
		attribute.Bool("builder.failover.https_eligible", usedWG && enabled && retryable),
		attribute.String("builder.failover.requested_transport", mode),
		attribute.String("builder.failover.outcome", outcome),
	))
}

func printDeploySuccess(ctx context.Context, appConfig *appconfig.Config, assignments *flaps.ListIPAssignmentsResponse) {
	io := iostreams.FromContext(ctx)
	var public, flycast bool
	if assignments != nil {
		for _, ip := range assignments.IPs {
			switch ip.Type() {
			case flaps.IPAssignmentTypePrivateV6:
				flycast = true
			case flaps.IPAssignmentTypeV4, flaps.IPAssignmentTypeSharedV4, flaps.IPAssignmentTypeV6:
				public = true
			}
		}
	}
	if appURL := appConfig.URL(); appURL != nil && public {
		// Check if this is a first launch (celebratory mode) or regular deploy (simple mode)
		isFirstLaunch, _ := ctx.Value(deploycontext.IsFirstLaunchKey).(bool)
		colorize := io.ColorScheme()

		if isFirstLaunch {
			// First launch: Show celebratory ASCII art and borders
			// Get terminal width for responsive borders
			termWidth := min(io.TerminalWidth(),
				// Cap at 120 for readability
				120)
			border := strings.Repeat("═", termWidth)

			// Print success box with ASCII art
			fmt.Fprintln(io.Out)
			fmt.Fprintln(io.Out, border)
			fmt.Fprintln(io.Out)

			// Print ASCII art with purple = characters
			successArt := `                                                %%@
                                               @%%@
                                                @@
                                                @@
                                                @@
                                               @@
                      %%#**=+%%%%              @@
                  %#+====-     =*+*%%         @@@
               %#+======-        :+==#%       @@
              %*========.          -+==*%    @@@
            %#+========-             *==+%   @@@
            #*=========.              ++=+% @@@
           %#+========+               .*==*%@@@
           %#=========+     ..    ..-..=*=+%@@
           %#=========+.  :: :     ..   *=+%@
           %#+========+:            .:  #=+#
           %%%#+======+=             .=:*=+#
           @@%+=======++.           :=-++=+%
           @@%#++======+-       :--=*. #==*%
          @@  %#*++====++:      .+#*- ++=*%
         @@    @%#*+++++*+.          +*=*%
        @@       @%*****+*=         +*+#%
       @@@         @%#****#:       +*+%@
       @@@          @@%%***%.     =**%%
         @@@@@@@@@@@ @@@@#**% ...=##%
                          %##*::+%%@
                           @#%=#%@
                           @@%%@
                          %%#%%@
                        %##**+#*%
                        ##**+*#*%
                         %%***#%@`

			// Replace = with purple =
			successArtColored := strings.ReplaceAll(successArt, "=", colorize.Purple("="))
			fmt.Fprintln(io.Out, successArtColored)

			fmt.Fprintln(io.Out)
			fmt.Fprintf(io.Out, "%s\n", colorize.Bold("🎉  SUCCESS! Your app is live and ready to use!  🎉"))
			fmt.Fprintln(io.Out)
			fmt.Fprintf(io.Out, "%s %s\n", colorize.Bold("Visit:"), colorize.Bold(colorize.Purple(appURL.String())))
			fmt.Fprintln(io.Out)
			fmt.Fprintln(io.Out, border)
			fmt.Fprintln(io.Out)
		} else {
			// Regular deploy: Simple, reliable output
			fmt.Fprintln(io.Out)
			fmt.Fprintf(io.Out, "Visit your newly deployed app at %s\n", colorize.Green(appURL.String()))
			fmt.Fprintln(io.Out)
		}
	} else if assignments != nil && !public && !flycast {
		fmt.Fprintln(io.Out, "\nYour app is deployed with no public or Flycast IP address.")
	} else if !flycast {
		fmt.Fprintln(io.Out, "\nYour app is deployed.")
	}
	if flycast {
		fmt.Fprintf(io.Out, "Flycast hostname: %s.flycast\n", appConfig.AppName)
	}
}

// Changing the builder transport cannot fix a failed RUN step or a registry
// transport failure after the build. Never start a new build after cancellation.
func canRetryBuild(ctx context.Context, err error) bool {
	return ctx.Err() == nil && !imgsrc.IsBuildFailure(err) && !imgsrc.IsRegistryBlobTransportError(err)
}

// httpsFailoverError picks the error to report when a build failed over
// WireGuard and again over HTTPS. Older org builders refuse BuildKit over
// HTTPS, so on them the retry never started and says nothing about why the
// build failed: report the WireGuard error first.
func httpsFailoverError(wireguardErr, httpsErr error) error {
	if !imgsrc.IsBuilderHTTPSUnsupported(httpsErr) {
		return httpsErr
	}
	return fmt.Errorf("%w\nRetrying the build over HTTPS failed too: %v", wireguardErr, httpsErr)
}

func parseDurationFlag(ctx context.Context, flagName string) (*time.Duration, error) {
	if !flag.IsSpecified(ctx, flagName) {
		return nil, nil
	}

	v := flag.GetString(ctx, flagName)
	if v == "none" {
		d := time.Duration(0)

		return &d, nil
	}

	duration, err := time.ParseDuration(v)
	if err == nil {
		return &duration, nil
	}

	if strings.Contains(err.Error(), "missing unit in duration") {
		asInt, err := strconv.Atoi(v)
		if err == nil {
			duration = time.Duration(asInt) * time.Second

			return &duration, nil
		}
	}

	return nil, fmt.Errorf("invalid duration value %v used for --%s flag: valid options are a number of seconds, number with time unit (i.e.: 5m, 180s) or 'none'", v, flagName)
}

// in a rare twist, the guest param takes precedence over CLI flags!
func deployToMachines(
	ctx context.Context,
	cfg *appconfig.Config,
	app *flaps.App,
	img *imgsrc.DeploymentImage,
) (err error) {
	var io = iostreams.FromContext(ctx)

	ctx, span := tracing.GetTracer().Start(ctx, "deploy_to_machines")
	defer span.End()
	cfg = configForImage(ctx, cfg, img)
	// It's important to push appConfig into context because MachineDeployment will fetch it from there
	ctx = appconfig.WithConfig(ctx, cfg)

	startTime := time.Now()
	var status metrics.DeployStatusPayload
	status.Operator, status.AgentName = metrics.OperatorFromSignals(clientsignals.DetectOnce())

	metrics.Started(ctx, "deploy")
	// TODO: remove this once there is nothing upstream using it
	metrics.Started(ctx, "deploy_machines")

	defer func() {
		if err != nil {
			status.Error = err.Error()
		}
		status.TraceID = span.SpanContext().TraceID().String()
		status.Duration = time.Since(startTime)
		metrics.DeployStatus(ctx, status)
		metrics.Status(ctx, "deploy_machines", err == nil)
	}()

	releaseCmdTimeout, err := parseDurationFlag(ctx, "release-command-timeout")
	if err != nil {
		return err
	}

	waitTimeout, err := parseDurationFlag(ctx, "wait-timeout")
	if err != nil {
		return err
	}

	leaseTimeout, err := parseDurationFlag(ctx, "lease-timeout")
	if err != nil {
		return err
	}

	bluegreenProxyWait, err := parseDurationFlag(ctx, "bluegreen-proxy-wait")
	if err != nil {
		return err
	}

	files, err := command.FilesFromCommand(ctx)
	if err != nil {
		return err
	}

	guest, err := flag.GetMachineGuest(ctx, nil)
	if err != nil {
		return err
	}

	excludeRegions := make(map[string]bool)
	for _, r := range flag.GetNonEmptyStringSlice(ctx, "exclude-regions") {
		excludeRegions[flag.NormalizeRegion(r)] = true
	}

	onlyRegions := make(map[string]bool)
	for _, r := range flag.GetNonEmptyStringSlice(ctx, "regions") {
		onlyRegions[flag.NormalizeRegion(r)] = true
	}

	excludeMachines := make(map[string]bool)
	for _, r := range flag.GetNonEmptyStringSlice(ctx, "exclude-machines") {
		excludeMachines[r] = true
	}

	onlyMachines := make(map[string]bool)
	for _, r := range flag.GetNonEmptyStringSlice(ctx, "only-machines") {
		onlyMachines[r] = true
	}

	processGroups := make(map[string]bool)
	for _, r := range flag.GetNonEmptyStringSlice(ctx, "process-groups") {
		processGroups[r] = true
	}

	// We default the flag to 0.33 so that --help can show the actual default value,
	// but internally we want to differentiate between the flag being specified and not.
	// We use 0.0 to denote unspecified, as that value is invalid for maxUnavailable.
	var maxUnavailable *float64 = nil
	if flag.IsSpecified(ctx, "max-unavailable") {
		maxUnavailable = new(flag.GetFloat64(ctx, "max-unavailable"))
		// Validation to ensure that 0.0 is *purely* the "unspecified" value
		if *maxUnavailable <= 0 {
			return fmt.Errorf("the value for --max-unavailable must be > 0")
		}
	}

	maxConcurrent := flag.GetInt(ctx, "max-concurrent")
	immediateMaxConcurrent := flag.GetInt(ctx, "immediate-max-concurrent")
	if maxConcurrent == defaultMaxConcurrent && immediateMaxConcurrent != defaultMaxConcurrent {
		maxConcurrent = immediateMaxConcurrent
	}

	status.AppName = app.Name
	status.OrgSlug = app.Organization.Slug
	status.AppID = fmt.Sprint(app.InternalNumericID)
	status.OrgID = fmt.Sprint(app.Organization.InternalNumericID)
	status.Image = img.Tag
	status.Strategy = cfg.DeployStrategy()
	if flag.GetString(ctx, "strategy") != "" {
		status.Strategy = flag.GetString(ctx, "strategy")
	}

	if flag.IsSpecified(ctx, "primary-region") {
		status.PrimaryRegion = flag.NormalizeRegionList(flag.GetString(ctx, "primary-region"))
	} else {
		status.PrimaryRegion = cfg.PrimaryRegion
	}

	status.FlyctlVersion = buildinfo.Info().Version.String()

	retriesFlag := flag.GetString(ctx, "deploy-retries")
	deployRetries := 0

	switch retriesFlag {
	case "auto":
		ldClient := launchdarkly.ClientFromContext(ctx)
		retries := ldClient.GetFeatureFlagValue("deploy-retries", 0.0).(float64)
		deployRetries = int(retries)

	default:
		var invalidRetriesErr = fmt.Errorf("--deploy-retries must be set to a positive integer, 0, or 'auto'")
		retries, err := strconv.Atoi(retriesFlag)
		if err != nil {
			return invalidRetriesErr
		}
		if retries < 0 {
			return invalidRetriesErr
		}

		span.SetAttributes(attribute.Int("set_deploy_retries", retries))
		deployRetries = retries
	}

	var ip = "public"
	if flag.GetBool(ctx, "flycast") || flag.GetBool(ctx, "attach") {
		ip = "private"
	} else if flag.GetBool(ctx, "no-public-ips") {
		ip = "none"
	}

	args := MachineDeploymentArgs{
		App:                   app,
		DeploymentImage:       img.Tag,
		ImagePin:              img.ImagePin(),
		ExplicitPin:           img.ExplicitPin,
		Strategy:              flag.GetString(ctx, "strategy"),
		EnvFromFlags:          flag.GetStringArray(ctx, "env"),
		PrimaryRegionFlag:     status.PrimaryRegion,
		SkipSmokeChecks:       flag.GetDetach(ctx) || !flag.GetBool(ctx, "smoke-checks"),
		SkipHealthChecks:      flag.GetDetach(ctx),
		SkipDNSChecks:         flag.GetDetach(ctx) || !flag.GetBool(ctx, "dns-checks"),
		SkipReleaseCommand:    flag.GetBool(ctx, "skip-release-command"),
		WaitTimeout:           waitTimeout,
		BluegreenProxyWait:    bluegreenProxyWait,
		StopSignal:            flag.GetString(ctx, "signal"),
		ReleaseCmdTimeout:     releaseCmdTimeout,
		LeaseTimeout:          leaseTimeout,
		MaxUnavailable:        maxUnavailable,
		Guest:                 guest,
		IncreasedAvailability: flag.GetBool(ctx, "ha"),
		AllocIP:               ip,
		Org:                   app.Organization.Slug,
		UpdateOnly:            flag.GetBool(ctx, "update-only"),
		Files:                 files,
		ExcludeRegions:        excludeRegions,
		OnlyRegions:           onlyRegions,
		ExcludeMachines:       excludeMachines,
		OnlyMachines:          onlyMachines,
		MaxConcurrent:         maxConcurrent,
		VolumeInitialSize:     flag.GetInt(ctx, "volume-initial-size"),
		ProcessGroups:         processGroups,
		DeployRetries:         deployRetries,
		BuildID:               img.BuildID,
		BuilderID:             img.BuilderID,
	}

	if flag.IsSpecified(ctx, "vm-cpus") {
		args.OverrideCPUs = guest.CPUs
	}
	if flag.IsSpecified(ctx, "vm-memory") {
		args.OverrideMemoryMB = guest.MemoryMB
	}

	var path = flag.GetString(ctx, "export-manifest")
	switch {
	case path == "-":
		manifest := NewManifest(app.Name, cfg, args)

		return manifest.Encode(io.Out)

	case path != "":
		if !strings.HasSuffix(path, ".json") {
			path += ".json"
		}
		manifest := NewManifest(app.Name, cfg, args)

		if err = manifest.WriteToFile(path); err != nil {
			return err
		}
		fmt.Fprintf(io.Out, "Deploy manifest saved to %s\n", path)

		return nil
	}

	md, err := NewMachineDeployment(ctx, args)
	if err != nil {
		sentry.CaptureExceptionWithFlapsAppInfo(ctx, err, "deploy", app)

		return err
	}

	// Reuse the egress check's lookup after first-deploy IP provisioning.
	// Allocation flags say nothing about addresses the app already has.
	assignments, ipErr := flapsutil.ClientFromContext(ctx).GetIPAssignments(ctx, app.Name)
	if ipErr != nil {
		assignments = nil
	} else if assignments != nil {
		ips.SanityCheckAppScopedEgressIps(ctx, nil, assignments, nil, status.Strategy)
	}

	err = md.DeployMachinesApp(ctx)
	if err != nil {
		sentry.CaptureExceptionWithFlapsAppInfo(ctx, err, "deploy", app)
	} else {
		printDeploySuccess(ctx, cfg, assignments)
	}

	return err
}

// determineAppConfig fetches the app config from a local file, or in its absence, from the API
func determineAppConfig(ctx context.Context) (cfg *appconfig.Config, err error) {
	ctx, configurationSpan := tracing.GetTracer().Start(ctx, "deployment_configuration")
	defer func() {
		tracing.RecordError(ctx, configurationSpan, err, "failed to configure deployment")
		configurationSpan.End()
	}()

	io := iostreams.FromContext(ctx)
	tb := render.NewTextBlock(ctx, "Verifying app config")
	appName := appconfig.NameFromContext(ctx)
	ctx, span := tracing.GetTracer().Start(ctx, "get_app_config")
	defer span.End()

	if cfg = appconfig.ConfigFromContext(ctx); cfg == nil {
		cfg, err = appconfig.FromRemoteApp(ctx, appName)
		if err != nil {
			tracing.RecordError(ctx, span, err, "get config from remote")

			return nil, command.AppLookupError(ctx, appName, err)
		}
	}

	if env := flag.GetStringArray(ctx, "env"); len(env) > 0 {
		parsedEnv, err := cmdutil.ParseKVStringsToMap(env)
		if err != nil {
			tracing.RecordError(ctx, span, err, "parse env")

			return nil, fmt.Errorf("failed parsing environment: %w", err)
		}
		cfg.SetEnvVariables(parsedEnv)
	}

	// Always prefer the app name passed via --app
	if appName != "" {
		cfg.AppName = appName
	}

	// Select once before validation, including when --image skips the build.
	// Show which file won when a project has more than one Compose file.
	if b := cfg.Build; b != nil && b.Compose != nil && b.Compose.File == "" && !cfg.IsStoredRelease() {
		path, err := cfg.DetectComposeFile()
		if err != nil {
			return nil, err
		}
		cfg.DetectedComposeFile = path
		fmt.Fprintf(io.ErrOut, "Using Compose file %s\n", path)
	}

	err, extraInfo := cfg.Validate(ctx)
	if extraInfo != "" {
		fmt.Fprint(io.Out, extraInfo)
	}
	if err != nil {
		tracing.RecordError(ctx, span, err, "validate config")

		return nil, err
	}

	if cfg.Deploy != nil && cfg.Deploy.Strategy != "rolling" && cfg.Deploy.Strategy != "canary" && cfg.Deploy.MaxUnavailable != nil {
		if !config.FromContext(ctx).JSONOutput {
			fmt.Fprintf(io.Out, "Warning: max-unavailable set for non-rolling strategy '%s', ignoring\n", cfg.Deploy.Strategy)
		}
	}

	tb.Done("Verified app config")

	return cfg, nil
}
