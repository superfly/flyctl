package launch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/logrusorgru/aurora"
	"github.com/samber/lo"
	"github.com/spf13/cobra"
	"github.com/superfly/client-signals/go"
	"github.com/superfly/flyctl/helpers"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/appsecrets"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/deploy"
	"github.com/superfly/flyctl/internal/command/launch/apptemplate"
	"github.com/superfly/flyctl/internal/command/launch/plan"
	"github.com/superfly/flyctl/internal/env"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/validation"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/metrics"
	"github.com/superfly/flyctl/internal/prompt"
	cmdstate "github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/scanner"
	"github.com/superfly/flyctl/terminal"
	"go.opentelemetry.io/otel/attribute"
)

func New() (cmd *cobra.Command) {
	const (
		long = `Create a new Fly app from the source code in the working directory (or
--path), or from a prebuilt image given with --image, write its fly.toml,
and deploy it. flyctl scans the source to detect the framework and builds a
plan: app name, organization, region, Machine size, and any databases or
storage the app needs. Arguments after ` + "`--`" + ` go to the framework's scanner.

By default the name comes from --name, an existing fly.toml or the directory
name, the organization is --org, FLY_ORG or your personal one, and the
region is --region, the primary_region of a fly.toml you launch with, or the
fastest one for you. If the plan includes Managed Postgres in another
region, the app launches there instead. In a terminal you see the plan and
can adjust it in the Fly.io web UI before anything is created; --yes skips
that question, and without a terminal the plan is used as is.

If the plan includes a new Managed Postgres cluster, which is billed
monthly, you're asked to confirm it after the app is created. --yes, or
running without a terminal, creates it without asking; pass --no-db to leave
it out.

--path sets the directory to scan and to write fly.toml in. An existing
fly.toml is looked for only in the working directory (or at --config), so
one in a different --path directory is overwritten without asking, and the
image is still built from the working directory.

A relative --config is read from the working directory and written under
--path. An absolute --config must be inside the launch directory. Launch
can update that config in place, but won't overwrite a different file when
copying it or changing formats with --json or --yaml.

If a fly.toml already exists, you're asked whether to launch with it; with
--yes or without a terminal, pass --copy-config to use it or
--copy-config=false to replace it. If an app you can access already has the
name, you're asked whether to continue, since ` + "`fly deploy`" + ` deploys to an
existing app. Without a terminal that stops the launch. If creation fails
because the directory name is taken but a second lookup finds no app,
fly asks before generating a new name. In scripts, use --generate-name or
specify a different --name. With --yes, fly can add a suffix automatically.

An app with no volume or database runs on two Machines (--ha) that stop when
idle (--auto-stop). If the app keeps data in memory or in a local SQLite
file, pass --ha=false --auto-stop=off for one Machine that stays on, or add
a volume with --volume to keep the data across restarts.

--no-deploy writes fly.toml without deploying, but the app and any planned
databases are still created; --no-db, --no-redis and --no-object-storage
skip those.

--template launches a ready-made app instead: a template's ID from
https://github.com/superfly/templates, or a folder in the same format. It
creates the database, Redis or bucket that the template needs, sets its
secrets and deploys it. fly asks for the template's inputs, or takes them
from --input. Without a terminal or with --yes, it doesn't ask.`
		short = `Create and configure a new app from source or a Docker image`
	)

	cmd = command.New("launch", short, long, run, command.RequireSession, command.LoadAppConfigIfPresent)
	cmd.Args = cobra.NoArgs

	flags := []flag.Flag{
		// Since launch can perform a deployment, we offer the full set of deployment flags for those using
		// the launch command in CI environments. We may want to rescind this decision down the line, because
		// the list of flags is long, but it follows from the precedent of already offering some deployment flags.
		// See a proposed 'flag grouping' feature in Viper that could help with DX: https://github.com/spf13/cobra/pull/1778
		deploy.CommonFlags,

		flag.Region(),
		flag.Org(),
		flag.NoDeploy(),
		flag.AppConfig(),
		flag.Bool{
			Name:        "generate-name",
			Description: "Always generate a name for the app, without prompting",
		},
		flag.String{
			Name:        "path",
			Description: `Path to the app source root, where fly.toml file will be saved`,
			Default:     ".",
		},
		flag.String{
			Name:        "name",
			Description: `Name of the new app`,
		},
		flag.Bool{
			Name:        "copy-config",
			Description: "Use the configuration file if present without prompting",
			Default:     false,
		},
		flag.Bool{
			Name:        "dockerignore-from-gitignore",
			Description: "If a .dockerignore does not exist, create one from .gitignore files",
			Default:     false,
		},
		flag.Int{
			Name:        "internal-port",
			Description: "Set internal_port for all services in the generated fly.toml",
			Default:     -1,
		},
		flag.String{
			Name:        "from",
			Description: "A github repo URL to use as a template for the new app",
		},
		flag.String{
			Name:        "into",
			Description: "Destination directory for github repo specified with --from",
		},
		flag.Bool{
			Name:        "attach",
			Description: "Attach this new application to the current application",
		},
		flag.Bool{
			Name:        "manifest",
			Description: "Output the generated manifest to stdout",
			Hidden:      true,
		},
		flag.String{
			Name:        "from-manifest",
			Description: "Path to a manifest file for Launch ('-' reads from stdin)",
			Hidden:      true,
		},
		// legacy launch flags (deprecated)
		flag.Bool{
			Name:        "legacy",
			Description: "Use the legacy CLI interface (deprecated)",
			Hidden:      true,
		},
		flag.Bool{
			Name:        "reuse-app",
			Description: "Continue even if app name clashes with an existent app",
			Default:     false,
			Hidden:      true,
		},
		flag.Bool{
			Name:        "no-db",
			Description: "Skip automatically provisioning a database",
			Default:     false,
		},
		flag.Bool{
			Name:        "no-redis",
			Description: "Skip automatically provisioning a Redis instance",
			Default:     false,
		},
		flag.Bool{
			Name:        "no-object-storage",
			Description: "Skip automatically provisioning an object storage bucket",
			Default:     false,
		},
		flag.Bool{
			Name:        "no-github-workflow",
			Description: "Skip automatically provisioning a GitHub fly deploy workflow",
			Default:     false,
		},
		flag.Bool{
			Name:        "json",
			Shorthand:   "j",
			Description: "Generate configuration in JSON format",
		},
		flag.Bool{
			Name:        "yaml",
			Description: "Generate configuration in YAML format",
		},
		// don't try to generate a name
		flag.Bool{
			Name:        "force-name",
			Description: "Force app name supplied by --name",
			Default:     false,
			Hidden:      true,
		},
		// like reuse-app, but non-legacy!
		flag.Bool{
			Name:        "no-create-app",
			Description: "Do not create an app",
			Default:     false,
			Hidden:      true,
			Aliases:     []string{"no-create"},
		},
		flag.String{
			Name:        "auto-stop",
			Description: "What to do with the app's Machines after a period of inactivity: 'off', 'stop', or 'suspend'",
			Default:     "stop",
		},
		flag.String{
			Name:        "command",
			Description: "The command to override the Docker CMD.",
		},
		flag.StringSlice{
			Name:        "volume",
			Shorthand:   "v",
			Description: "Volume to mount, in the form of <volume_name>:/path/inside/machine[:<options>]",
		},
		flag.StringArray{
			Name:        "secret",
			Description: "Set of secrets in the form of NAME=VALUE pairs. Can be specified multiple times.",
		},
		flag.String{
			Name:        "template",
			Description: "Launch an app template: a template's ID from https://github.com/superfly/templates, or a folder in that format",
		},
		flag.StringArray{
			Name:        "input",
			Description: "With --template, an input's value as NAME=value. Can be given more than once",
		},
		flag.String{
			Name:        "target",
			Description: "With --template, where it runs: machine or sprite. Defaults to the template's recommended target",
		},
		flag.String{
			Name:        "db",
			Description: "Provision Postgres. Use --db for the default, --db mpg or --db=mpg for managed, and --db upg or --db=upg for unmanaged (alias legacy). Use --db=false, --db=no or --db=0 to skip it.",
			NoOptDefVal: "true",
		},
	}

	flag.Add(cmd, flags...)

	cmd.AddCommand(NewPlan())

	return
}

func getManifestArgument(ctx context.Context) (*LaunchManifest, error) {
	path := flag.GetString(ctx, "from-manifest")
	if path == "" {
		return nil, nil
	}

	var jsonDecoder *json.Decoder
	if path != "-" {
		manifestJson, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		reader := bytes.NewReader(manifestJson)
		jsonDecoder = json.NewDecoder(reader)
	} else {
		// Read from stdin
		stdin := iostreams.FromContext(ctx).In
		jsonDecoder = json.NewDecoder(stdin)
	}

	var manifest LaunchManifest
	err := jsonDecoder.Decode(&manifest)
	if err != nil {
		return nil, err
	}

	return &manifest, nil
}

// launchUiAvailable reports whether a recoverable error can wait for the Launch
// UI. Modes that never offer the UI return the original error immediately.
func launchUiAvailable(ctx context.Context) bool {
	return plan.GetPlanStep(ctx) == "" &&
		!flag.GetYes(ctx) &&
		!flag.GetBool(ctx, "manifest") &&
		iostreams.FromContext(ctx).IsInteractive() &&
		!env.IsCI()
}

func stdoutToStderr(ctx context.Context) (context.Context, func()) {
	streams := *iostreams.FromContext(ctx)
	streams.Out = streams.ErrOut

	stdout, termLogger := os.Stdout, terminal.DefaultLogger
	os.Stdout = os.Stderr
	terminal.DefaultLogger = logger.New(os.Stderr, termLogger.Level(), true).AndLogToFile()

	return iostreams.NewContext(ctx, &streams), func() {
		os.Stdout, terminal.DefaultLogger = stdout, termLogger
	}
}

func setupFromTemplate(ctx context.Context) (context.Context, *appconfig.Config, error) {
	from := flag.GetString(ctx, "from")
	if from == "" {
		return ctx, nil, nil
	}

	into := flag.GetString(ctx, "into")

	if into == "" && flag.GetBool(ctx, "attach") {
		into = filepath.Join(".", "fly", "apps", filepath.Base(from))
	}

	if into == "" {
		into = "."
	} else {
		err := os.MkdirAll(into, 0755) // skipcq: GSC-G301
		if err != nil {
			return ctx, nil, fmt.Errorf("failed to create directory: %w", err)
		}
	}

	var parentConfig *appconfig.Config

	entries, err := os.ReadDir(into)
	if err != nil {
		return ctx, nil, fmt.Errorf("failed to read directory: %w", err)
	}
	if len(entries) > 0 {
		return ctx, nil, errors.New("directory not empty, refusing to clone from git")
	}

	fmt.Printf("Launching from git repo %s\n", from)

	cmd := gitCloneCmd(iostreams.FromContext(ctx).CanPromptSubprocess(), from, into)
	if err := cmd.Run(); err != nil {
		return ctx, nil, err
	}

	if into != "." {
		err := os.Chdir(into)
		if err != nil {
			return ctx, nil, fmt.Errorf("failed to change directory: %w", err)
		}

		wd, err := os.Getwd()
		if err != nil {
			return ctx, nil, fmt.Errorf("failed determining working directory: %w", err)
		}

		ctx = cmdstate.WithWorkingDirectory(ctx, wd)
		parentConfig = appconfig.ConfigFromContext(ctx)
	}

	ctx = appconfig.WithConfig(ctx, nil)
	ctx, err = command.LoadAppConfigIfPresent(ctx)

	return ctx, parentConfig, err
}

// Write each marker immediately. A forced exit can prevent the command span
// from being exported, but preflight still collects stderr.
func preflightLaunchPhase(ctx context.Context, phase string) {
	if os.Getenv("FLY_PREFLIGHT_LAUNCH_PHASES") != "1" {
		return
	}
	fmt.Fprintln(iostreams.FromContext(ctx).ErrOut, "preflight launch:", phase)
	_, step := tracing.GetTracer().Start(ctx, "launch.preflight."+strings.ReplaceAll(phase, " ", "_"))
	step.End()
}

// Some planning steps tolerate lookup failures. Check the deadline even if
// the step returned success so a stalled lookup can't lead to a create.
func preflightPlanRead(ctx context.Context, phase string) (context.Context, func() error) {
	if os.Getenv("FLY_PREFLIGHT_LAUNCH_PHASES") != "1" {
		return ctx, func() error { return nil }
	}
	preflightLaunchPhase(ctx, phase)
	read, cancel := context.WithTimeoutCause(ctx, 20*time.Second, fmt.Errorf("preflight launch %s: %w", phase, context.DeadlineExceeded))

	return read, func() error {
		err := context.Cause(read)
		cancel()
		if err == nil {
			preflightLaunchPhase(ctx, phase+" returned")
		}

		return err
	}
}

func run(ctx context.Context) (err error) {
	if flag.IsSpecified(ctx, "template") {
		ref := flag.GetString(ctx, "template")
		if ref == "" {
			return errors.New("--template needs a template's ID or a folder")
		}

		return apptemplate.Launch(ctx, ref, checkBillingStatus)
	}
	for _, name := range []string{"input", "target"} {
		if flag.IsSpecified(ctx, name) {
			return fmt.Errorf("--%s needs --template", name)
		}
	}

	io := iostreams.FromContext(ctx)

	tp, err := tracing.InitTraceProviderWithoutApp(ctx)
	if err != nil {
		fmt.Fprintf(io.ErrOut, "failed to initialize tracing library: =%v", err)

		return err
	}

	defer func() {
		shutdownCtx, cancel := context.WithTimeoutCause(context.Background(), 500*time.Millisecond, fmt.Errorf("flushing launch traces: %w", context.DeadlineExceeded))
		defer cancel()
		tp.Shutdown(shutdownCtx)
	}()

	ctx, span := tracing.CMDSpan(ctx, "cmd.launch")
	defer span.End()
	preflightLaunchPhase(ctx, "startup")

	startTime := time.Now()
	var status metrics.LaunchStatusPayload
	status.Operator, status.AgentName = metrics.OperatorFromSignals(clientsignals.DetectOnce())
	metrics.Started(ctx, "launch")

	var state *launchState = nil
	// Problems only the Launch UI can fix, while it hasn't fixed them. The
	// user saw them listed; launch metrics record them with the error.
	var unresolved *recoverableErrorBuilder

	if !noCreateApp(ctx) {
		defer func() {
			if err != nil {
				tracing.RecordError(ctx, span, err, "launch failed")
				status.Error = err.Error()
				if problems := unresolved.summary(); problems != "" {
					status.Error += ": " + problems
				}

				if state != nil && state.sourceInfo != nil && state.sourceInfo.FailureCallback != nil {
					err = state.sourceInfo.FailureCallback(err)
				}
			}

			if renamed := state.reportTo(&status); renamed {
				span.SetAttributes(attribute.String("app.name", status.AppName))
			}

			status.TraceID = span.SpanContext().TraceID().String()
			status.Duration = time.Since(startTime)
			metrics.LaunchStatus(ctx, status)
		}()
	}

	if err := warnLegacyBehavior(ctx); err != nil {
		return err
	}

	// Validate conflicting postgres flags
	if err := validatePostgresFlags(ctx); err != nil {
		return err
	}

	if err := validation.ValidateCompressionFlag(flag.GetString(ctx, "compression")); err != nil {
		return err
	}

	if err := validation.ValidateCompressionLevelFlag(flag.GetInt(ctx, "compression-level")); err != nil {
		return err
	}

	var (
		launchManifest *LaunchManifest
		cache          *planBuildCache
	)

	launchManifest, err = getManifestArgument(ctx)
	if err != nil {
		return err
	}

	planStep := plan.GetPlanStep(ctx)

	if launchManifest != nil && planStep != "generate" {
		// we loaded a manifest...
		cache = &planBuildCache{
			appConfig:        launchManifest.Config,
			sourceInfo:       nil,
			appNameValidated: true,
			warnedNoCcHa:     true,
		}
	}

	if launchManifest != nil {
		normalizeLoadedManifest(ctx, launchManifest)
	}

	if launchManifest != nil && launchManifest.Plan != nil {
		if err := resolveManifestRegion(ctx, launchManifest.Plan); err != nil {
			return err
		}
	}

	if launchManifest == nil && flag.GetBool(ctx, "manifest") &&
		flag.GetString(ctx, "manifest-path") == "" && !io.IsStdoutTTY() {
		var restore func()
		ctx, restore = stdoutToStderr(ctx)
		defer restore()
	}

	// "--from" arg handling
	parentCtx := ctx
	ctx, parentConfig, err := setupFromTemplate(ctx)
	if err != nil {
		return err
	}

	if err := checkLaunchDir(ctx); err != nil {
		return err
	}

	canEnterUi := launchUiAvailable(ctx)

	recoverableErrors := recoverableErrorBuilder{canEnterUi: canEnterUi}

	if launchManifest == nil {
		launchManifest, cache, err = buildManifest(ctx, parentConfig, &recoverableErrors)
		if err != nil {
			var recoverableErr recoverableInUiError
			if !errors.As(err, &recoverableErr) || !canEnterUi {
				// Populate status from partial manifest so metrics
				// events carry org/app context even on early failures.
				if launchManifest != nil && launchManifest.Plan != nil {
					status.AppName = launchManifest.Plan.AppName
					status.OrgSlug = launchManifest.Plan.OrgSlug
					status.Region = launchManifest.Plan.RegionCode
					status.FlyctlVersion = launchManifest.Plan.FlyctlVersion.String()
					status.ScannerFamily = launchManifest.Plan.ScannerFamily
				}

				return err
			}
		}

		manifestFlag := flag.GetBool(ctx, "manifest")
		manifestPath := flag.GetString(ctx, "manifest-path")

		if manifestFlag {
			if manifestPath != "" {
				var buf bytes.Buffer
				jsonEncoder := json.NewEncoder(&buf)
				jsonEncoder.SetIndent("", "  ")
				if err := jsonEncoder.Encode(launchManifest); err != nil {
					return err
				}

				return helpers.WriteFileAtomically(manifestPath, buf.Bytes(), 0o600)
			}

			jsonEncoder := json.NewEncoder(io.Out)
			jsonEncoder.SetIndent("", "  ")

			return jsonEncoder.Encode(launchManifest)
		}
	}

	// Override internal port if requested using --internal-port flag
	if n := flag.GetInt(ctx, "internal-port"); n > 0 {
		launchManifest.Plan.HttpServicePort = n
	}

	span.SetAttributes(attribute.String("app.name", launchManifest.Plan.AppName))

	status.AppName = launchManifest.Plan.AppName
	status.OrgSlug = launchManifest.Plan.OrgSlug
	status.Region = launchManifest.Plan.RegionCode
	status.HighAvailability = launchManifest.Plan.HighAvailability

	if len(launchManifest.Plan.Compute) > 0 {
		vm := launchManifest.Plan.Compute[0]
		status.VM.Size = vm.Size
		status.VM.Memory = vm.Memory
		status.VM.ProcessN = len(vm.Processes)
	}

	status.HasPostgres = launchManifest.Plan.Postgres.FlyPostgres != nil || launchManifest.Plan.Postgres.ManagedPostgres != nil
	status.HasRedis = launchManifest.Plan.Redis.UpstashRedis != nil
	status.HasSentry = launchManifest.Plan.Sentry

	status.ScannerFamily = launchManifest.Plan.ScannerFamily
	status.FlyctlVersion = launchManifest.Plan.FlyctlVersion.String()

	preflightLaunchPhase(ctx, "plan ready")
	state, err = stateFromManifest(ctx, *launchManifest, cache, &recoverableErrors)
	if err != nil {
		return err
	}

	summary, err := state.PlanSummary(ctx)
	if err != nil {
		return err
	}

	family := ""
	if state.sourceInfo != nil {
		family = state.sourceInfo.Family
	}

	if planStep == "" {
		colorize := io.ColorScheme()

		// Get terminal width for responsive borders
		termWidth := min(io.TerminalWidth(),
			// Cap at 120 for readability
			120)
		border := strings.Repeat("═", termWidth)

		// Print top border
		fmt.Fprintln(io.Out)
		fmt.Fprintln(io.Out, border)
		fmt.Fprintln(io.Out)

		// Print ASCII art with purple = characters
		art := `


                       %%%%%%%
                  %#+++=.  .:+*+*#%%
               %#+=====:       :++=+#%
             %#+======-          .++==#%
            %*=======+.            .+==+%
           %#========+               *==+%
           #+========+              = *==*%
           #=========+           .. : .*=+#
           #=========*    ==      .:   *==*%
           #+========+-             :. +==*%
           #*=========+              :-*==*%         %@
           %#**+======+-           .-. #==*%      @%%%%@
           %%#++=======+:      .::.   :*=+%       @%
           %%%#*++=====++.            #=+#%      @%@
          %%  %%#*++++++*+.          **+#@       %@
         %%     @%#***+++*+         =*+#%%      %%
        @@        @%%##*****       :*+%@%%%    %%
        @@        @@@@%#***##     .**%%   %% %%%
        @      @@@@  @@@%%#**%   .+#%@     @%%
        @@@@@@@           @%#*#.:*%%
                            @%#**%@
                             @@%@@
                            %%#%%%
                          @#***+**%
                          %**+***#%
                          @@%#+*#%

`
		// Replace = with purple =
		artColored := strings.ReplaceAll(art, "=", colorize.Purple("="))
		fmt.Fprintln(io.Out, artColored)

		// Print header text
		fmt.Fprintf(io.Out, "%s\n\n", colorize.Bold(fmt.Sprintf("We're about to launch your %s on Fly.io. %s", familyToAppType(family), colorize.Purple("Here's what you're getting:"))))

		// Print summary table
		fmt.Fprintln(io.Out, summary)

		// Print bottom border
		fmt.Fprintln(io.Out, border)
		fmt.Fprintln(io.Out)
	}

	if errors := recoverableErrors.build(); errors != "" {

		fmt.Fprintf(io.ErrOut, "\n%s\n%s\n", aurora.Reverse(aurora.Red("The following problems must be fixed in the Launch UI:")), errors)
		unresolved = &recoverableErrors
	}

	// Give the user a chance to change the proposal at the existing prompt.
	if err := state.warnTrialAddOns(ctx, nil); err != nil {
		return err
	}

	editInUi := false
	uiOutcome := "unavailable"
	if !flag.GetBool(ctx, "yes") && planStep == "" {
		colorize := io.ColorScheme()
		if unresolved != nil {
			editInUi, err = prompt.ConfirmYes(ctx, "Would you like to continue in the web UI?")
			if err == nil && !editInUi {
				uiOutcome = "declined"
			}
		} else {
			editInUi, err = prompt.Confirm(ctx, colorize.Yellow("Do you want to tweak these settings before proceeding?"))
		}
		fmt.Fprintln(io.Out)

		if err != nil && !errors.Is(err, prompt.ErrNonInteractive) {
			return err
		}
	}

	if editInUi {
		proposed := state.Plan
		uiCtx, err := cmdstate.WithLocalHostname(ctx)
		if err != nil {
			return err
		}
		err = state.EditInWebUi(uiCtx)
		if err != nil {
			return err
		}
		// The plan may have reached the UI with a region placements rejected.
		status.Region = state.Plan.RegionCode
		unresolved = nil
		if err := state.warnTrialAddOns(ctx, proposed); err != nil {
			return err
		}
	} else if unresolved != nil {
		failure := incompletePlanError{problems: unresolved, uiOutcome: uiOutcome}
		span.SetAttributes(failure.traceAttributes()...)
		return failure
	}

	err = state.Launch(ctx)
	if err != nil {
		return flapsutil.WithAppAuthorizationHint(ctx, err, state.Plan.AppName, state.appNameSource())
	}

	if flag.GetBool(ctx, "attach") && parentConfig != nil && !noCreateApp(ctx) {
		ctx, err = command.LoadAppConfigIfPresent(ctx)
		if err != nil {
			return err
		}

		config := appconfig.ConfigFromContext(ctx)

		exports := config.Experimental.Attached.Secrets.Export

		if len(exports) > 0 {
			flycast := config.AppName + ".flycast"
			for name, secret := range exports {
				exports[name] = strings.ReplaceAll(secret, "${FLYCAST_URL}", flycast)
			}

			flapsClient := flapsutil.ClientFromContext(parentCtx)
			err = appsecrets.Update(parentCtx, flapsClient, parentConfig.AppName, exports, nil)
			if err != nil {
				return flapsutil.WithAppAuthorizationHint(parentCtx, err, parentConfig.AppName, "parent app configuration")
			}

			fmt.Fprintf(io.Out, "Set secrets on %s: %s\n", parentConfig.AppName, strings.Join(lo.Keys(exports), ", "))
		}
	}

	return nil
}

// The CLI renders Description and Suggestion locally. Error is also recorded
// in traces, so it only includes the UI outcome.
type incompletePlanError struct {
	problems  *recoverableErrorBuilder
	uiOutcome string
}

func (e incompletePlanError) Error() string {
	return "launch plan is incomplete (Launch UI " + e.uiOutcome + ")"
}

func (e incompletePlanError) Description() string {
	return strings.TrimSuffix(e.problems.build(), "\n")
}

func (e incompletePlanError) Suggestion() string {
	return "Correct the settings above and rerun fly launch, or continue in the Launch UI from an interactive terminal."
}

func (e incompletePlanError) traceAttributes() []attribute.KeyValue {
	fields := make([]string, 0, len(e.problems.errors))
	for _, problem := range e.problems.errors {
		fields = append(fields, problem.field)
	}
	return []attribute.KeyValue{
		attribute.StringSlice("launch.incomplete_plan.fields", fields),
		attribute.String("launch.incomplete_plan.ui_outcome", e.uiOutcome),
	}
}

// familyToAppType returns a string that describes the app type based on the source info
// For example, "Dockerfile" apps would return "app" but a rails app would return "Rails app"
func familyToAppType(family string) string {
	switch family {
	case "Dockerfile":
		return "app"
	case "":
		return "app"
	}

	return fmt.Sprintf("%s app", family)
}

// warnLegacyBehavior warns the user if they are using a legacy flag
func warnLegacyBehavior(ctx context.Context) error {
	// TODO(Allison): We probably want to support re-configuring an existing app, but
	// that is different from the launch-into behavior of reuse-app, which basically just deployed.
	if flag.IsSpecified(ctx, "reuse-app") {
		return flyerr.GenericErr{
			Err:     "the --reuse-app flag is no longer supported. you are likely looking for 'fly deploy'",
			Suggest: "for now, you can use 'fly launch --legacy --reuse-app', but this will be removed in a future release",
		}
	}

	return nil
}

// validatePostgresFlags checks for conflicting postgres-related flags
func validatePostgresFlags(ctx context.Context) error {
	dbFlag := flag.GetString(ctx, "db")
	noDb := flag.GetBool(ctx, "no-db")

	// Normalize db flag values
	normalizedDB, dbFlagOK := plan.NormalizeDBFlag(dbFlag)
	if !dbFlagOK {
		return flyerr.GenericErr{
			Err:     fmt.Sprintf("Invalid value '%s' for --db flag", dbFlag),
			Suggest: "Use mpg (managed), upg or legacy (unmanaged), true (default type), or false, no or 0 (skip Postgres).",
		}
	}
	dbFlag = normalizedDB

	// Check if db flag conflicts with --no-db
	if dbFlag != "" && noDb {
		return flyerr.GenericErr{
			Err:     "Cannot specify both --db and --no-db",
			Suggest: "Remove either --db or --no-db",
		}
	}

	return nil
}

// A trial can create the app even when an add-on needs a payment method.
// The API decides whether this organization qualifies.
func (state *launchState) warnTrialAddOns(ctx context.Context, proposed *plan.LaunchPlan) error {
	step := plan.GetPlanStep(ctx)
	tigris := state.Plan.ObjectStorage.TigrisObjectStorage != nil && (step == "" || step == "tigris")
	redis := state.Plan.Redis.UpstashRedis != nil && (step == "" || step == "redis")
	if noCreateApp(ctx) || (!tigris && !redis) {
		return nil
	}
	org, err := state.Org(ctx)
	if err != nil || org.BillingStatus != uiex.BillingStatusTrialActive {
		return err
	}

	// Only warn about new selections after an edit. The UI calls the
	// personal org "personal" even if the manifest used its raw slug.
	showBilling := true
	if proposed != nil && (proposed.OrgSlug == org.Slug || proposed.OrgSlug == org.RawSlug) {
		tigris = tigris && proposed.ObjectStorage.TigrisObjectStorage == nil
		redis = redis && proposed.Redis.UpstashRedis == nil
		showBilling = proposed.ObjectStorage.TigrisObjectStorage == nil && proposed.Redis.UpstashRedis == nil
	}

	var names []string
	if tigris {
		names = append(names, "Tigris object storage")
	}
	if redis {
		names = append(names, "Upstash Redis")
	}
	if len(names) == 0 {
		return nil
	}
	out := iostreams.FromContext(ctx).ErrOut
	fmt.Fprintf(out, "On a trial, %s may require a payment method.\n", strings.Join(names, " and "))
	if showBilling {
		fmt.Fprintf(out, "To add one, ask an admin or visit https://fly.io/dashboard/%s/billing\n", org.Slug)
		if step == "" {
			fmt.Fprintln(out, "If provisioning fails, the app will already exist.")
		}
	}

	// The opt-out flags only affect the scanner's defaults.
	inferred := step == "" && proposed == nil && flag.GetString(ctx, "from-manifest") == ""
	if tigris && inferred {
		fmt.Fprintln(out, "If you don't need a bucket, use --no-object-storage to skip it.")
	}
	if tigris && state.sourceInfo != nil && state.sourceInfo.DatabaseDesired == scanner.DatabaseKindSqlite {
		fmt.Fprintln(out, "If you use Litestream to back up SQLite to Tigris, keep the bucket.")
	}
	if redis && inferred {
		fmt.Fprintln(out, "Use --no-redis to skip creating Redis and setting REDIS_URL.")
	}

	if proposed != nil {
		proceed, err := prompt.ConfirmYes(ctx, "Create the app with the selected add-ons?")
		if err != nil {
			return err
		}
		if !proceed {
			return errors.New("launch canceled")
		}
	}

	return nil
}

// checkBillingStatus stops a launch into an organization that needs a payment
// method before it can run Machines, and displays appropriate messaging.
// Without canPrompt it returns payment errors without opening a browser.
// Overdue billing is advisory here: the API owns enforcement and exemptions.
func checkBillingStatus(ctx context.Context, org *uiex.Organization, canPrompt bool) error {
	return checkBillingStatusWithConfirm(ctx, org, canPrompt, prompt.Confirm)
}

func checkBillingStatusWithConfirm(ctx context.Context, org *uiex.Organization, canPrompt bool, confirm func(context.Context, string) (bool, error)) error {
	billingURL := fmt.Sprintf("https://fly.io/dashboard/%s/billing", org.Slug)
	needsPaymentMethod := org.BillingStatus == uiex.BillingStatusSourceRequired || org.BillingStatus == uiex.BillingStatusTrialEnded

	paymentError := flyerr.GenericErr{
		Err:     fmt.Sprintf("organization %s needs a payment method to launch apps", org.Slug),
		Suggest: fmt.Sprintf("Add one at %s, then run 'fly launch' again.", billingURL),
	}
	if org.BillingStatus == uiex.BillingStatusTrialEnded {
		paymentError.Err = fmt.Sprintf("the trial for organization %s has ended; a payment method is required to launch apps", org.Slug)
	}

	if !canPrompt && needsPaymentMethod {
		return paymentError
	}

	// These statuses do not by themselves mean a launch must fail. Report the
	// billing issue without overriding the API's decision to allow an operation.
	if org.BillingStatus == uiex.BillingStatusPastDue || org.BillingStatus == uiex.BillingStatusDelinquent {
		fmt.Fprintf(iostreams.FromContext(ctx).ErrOut,
			"Warning: organization %s has overdue invoices. Review billing and pay any outstanding invoices at %s/invoices. Some billable operations may be blocked until billing is resolved.\n",
			org.Slug, billingURL)
		return nil
	}

	if !canPrompt {
		return nil
	}

	io := iostreams.FromContext(ctx)
	colorize := io.ColorScheme()

	switch org.BillingStatus {
	case uiex.BillingStatusTrialActive:
		fmt.Fprintf(io.Out, "%s\n\n", colorize.Purple("✓ Your free trial is active."))

	case uiex.BillingStatusSourceRequired, uiex.BillingStatusTrialEnded:
		// User needs to add a payment method. The returned error carries the
		// full reason and the billing URL, so keep this line short rather than
		// printing the same sentence twice.
		promptReason := "! You'll need to add a payment method in order to proceed."
		if org.BillingStatus == uiex.BillingStatusTrialEnded {
			promptReason = "! Your free trial has ended. You'll need to add a payment method in order to proceed."
		}
		fmt.Fprintf(io.Out, "%s\n", colorize.Yellow(promptReason))
		fmt.Fprintln(io.Out)

		addPayment, err := confirm(ctx, "Would you like to do this now?")
		if err != nil {
			return err
		}

		if addPayment {
			// Open billing dashboard URL
			fmt.Fprintln(io.Out)
			fmt.Fprintf(io.Out, "Opening billing dashboard: %s\n", colorize.Bold(billingURL))

			// Try to open the URL in the browser
			if err := openBrowser(billingURL); err != nil {
				fmt.Fprintf(io.ErrOut, "Could not open browser automatically. Please visit: %s\n", billingURL)
			}
		}

		return paymentError

	case uiex.BillingStatusCreditsExhausted, uiex.BillingStatusPrepaidCreditsExhausted:
		fmt.Fprintf(io.ErrOut, "Warning: organization %s is out of credit, so new Machines can't start. Review billing at %s.\n", org.Slug, billingURL)

	case uiex.BillingStatusCurrent, uiex.BillingStatusSuspended, uiex.BillingStatusBillingSuspended, uiex.BillingStatusSpendLimitReached:

	default:
		// Unknown billing status - log but don't block
		fmt.Fprintf(io.ErrOut, "Warning: Unknown billing status: %s\n", org.BillingStatus)
	}

	return nil
}

// openBrowser attempts to open the given URL in the default browser
func openBrowser(url string) error {
	var cmd *exec.Cmd

	// Determine the OS and use the appropriate command
	// We can't use runtime.GOOS directly in exec context, so we check the environment
	if _, err := exec.LookPath("open"); err == nil {
		// macOS
		cmd = exec.Command("open", url)
	} else if _, err := exec.LookPath("xdg-open"); err == nil {
		// Linux
		cmd = exec.Command("xdg-open", url)
	} else if _, err := exec.LookPath("cmd"); err == nil {
		// Windows
		cmd = exec.Command("cmd", "/c", "start", url)
	} else {
		return fmt.Errorf("could not determine how to open browser")
	}

	return cmd.Start()
}

// gitCloneCmd builds the `git clone` for `fly launch --from`. When flyctl
// can't prompt, git is told not to either: it asks for credentials on
// /dev/tty, not stdin, so an agent or CI job that has a terminal but no one
// at it would otherwise hang on a private repo. A GIT_TERMINAL_PROMPT the
// caller set themselves is left alone.
func gitCloneCmd(interactive bool, from, into string) *exec.Cmd {
	cmd := exec.Command("git", "clone", "--recurse-submodules", from, into)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if !interactive {
		if _, set := os.LookupEnv("GIT_TERMINAL_PROMPT"); !set {
			cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		}
	}

	return cmd
}
