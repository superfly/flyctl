package launch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/docker/go-units"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/helpers"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/appsecrets"
	"github.com/superfly/flyctl/internal/build/imgsrc"
	"github.com/superfly/flyctl/internal/command/launch/plan"
	"github.com/superfly/flyctl/internal/command/mpg"
	"github.com/superfly/flyctl/internal/env"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/haikunator"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/requestauth"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/iostreams"
)

// Launch launches the app described by the plan. This is the main entry point for launching a plan.
func (state *launchState) Launch(ctx context.Context) (err error) {
	ctx, span := tracing.GetTracer().Start(ctx, "state.launch")
	defer span.End()

	io := iostreams.FromContext(ctx)

	if err := state.updateComputeFromDeprecatedGuestFields(ctx); err != nil {
		return err
	}

	state.updateConfig(ctx)

	if err := state.validateExtensions(ctx); err != nil {
		return err
	}

	org, err := state.orgCompact(ctx)
	if err != nil {
		return err
	}
	if !state.validateHighAvailability(ctx, state.Plan, org.Billable) {
		state.Plan.HighAvailability = false
	}

	planStep := plan.GetPlanStep(ctx)
	if planStep == "" && !noCreateApp(ctx) && state.willCreateManagedPostgresCluster(planStep) {
		if err := state.checkManagedPostgresCreation(ctx, org); err != nil {
			return err
		}
	}

	createdAppName := ""
	if planStep == "" || planStep == "generate" {
		if err = state.satisfyScannerBeforeLaunch(ctx); err != nil {
			return err
		}
	}

	if !noCreateApp(ctx) && (planStep == "" || planStep == "create") {
		app, err := state.createApp(ctx)
		if err != nil {
			return err
		}
		createdAppName = app.Name

		colorize := io.ColorScheme()
		fmt.Fprintf(io.Out, "%s\n\n", colorize.Green(fmt.Sprintf("Created app '%s' in organization '%s'", app.Name, org.Slug)))
		fmt.Fprintf(io.Out, "Admin URL: %s\n", colorize.Purple(fmt.Sprintf("https://fly.io/apps/%s", app.Name)))
		fmt.Fprintf(io.Out, "Hostname: %s\n", colorize.Purple(fmt.Sprintf("%s.fly.dev", app.Name)))

		if planStep == "create" {
			return nil
		}
	}

	if !noCreateApp(ctx) {
		if err = state.confirmManagedPostgresCreation(ctx, createdAppName, planStep); err != nil {
			return err
		}
	}

	flapsClient := flapsutil.ClientFromContext(ctx)

	// TODO: ideally this would be passed as a part of the plan to the Launch UI
	// and allow choices of what actions are desired to be make there.
	if state.sourceInfo != nil && state.sourceInfo.GitHubActions.Deploy {
		if planStep == "" || planStep == "generate" {
			if err = state.setupGitHubActions(ctx, state.Plan.AppName); err != nil {
				return err
			}
		}
	}

	if err = state.satisfyScannerBeforeDb(ctx); err != nil {
		return err
	}
	// TODO: Return rich info about provisioned DBs, including things
	//       like public URLs.

	// A failed database or storage provider stops the launch just before the
	// deploy rather than here, so fly.toml still gets written and `fly deploy`
	// works once the failure is fixed.
	var dbErr error
	if !noCreateApp(ctx) && planStep != "generate" {
		dbErr = state.createDatabases(ctx)
	}

	// A later step can fail too; keep this error and its recovery steps.
	defer func() {
		if dbErr != nil && err != nil && !errors.Is(err, dbErr) {
			err = errors.Join(err, dbErr)
			// The CLI prints only the first suggestion in an error chain.
			// Even an empty suggestion on the later error can hide this one.
			if hint := flyerr.GetErrorSuggestion(dbErr); hint != "" && hint != flyerr.GetErrorSuggestion(err) {
				err = fmt.Errorf("%w\n%s", err, hint)
			}
		}
	}()

	if planStep != "" && planStep != "deploy" && planStep != "generate" {
		return dbErr
	}

	if planStep == "" || planStep == "generate" {
		if err = state.satisfyScannerAfterDb(ctx); err != nil {
			return err
		}
		if err = state.createDockerIgnore(ctx); err != nil {
			return err
		}
	}

	// Sentry
	if !noCreateApp(ctx) {
		if err = state.launchSentry(ctx, state.Plan.AppName); err != nil {
			return err
		}
	}

	if planStep != "generate" {
		// Override internal port if requested using --internal-port flag
		if n := flag.GetInt(ctx, "internal-port"); n > 0 {
			state.appConfig.SetInternalPort(n)
		}
	}

	// if the user specified a command, set it in the app config
	if flag.GetString(ctx, "command") != "" {
		if state.appConfig.Processes == nil {
			state.appConfig.Processes = make(map[string]string)
		}

		state.appConfig.Processes["app"] = flag.GetString(ctx, "command")
	}

	volumes := flag.GetStringSlice(ctx, "volume")
	if len(volumes) == 0 && state.Dockerfile != nil && state.Dockerfile.Volume != "" {
		volumes = []string{state.Dockerfile.Volume}
	}
	if len(volumes) > 0 {
		v := volumes[0]
		splittedIDDestOpts := strings.Split(v, ":")

		if len(splittedIDDestOpts) < 2 {
			re := regexp.MustCompile(`(?m)^VOLUME\s+(\[\s*")?(\/[\w\/]*?(\w+))("\s*\])?\s*$`)
			m := re.FindStringSubmatch(splittedIDDestOpts[0])

			if len(m) > 0 {
				state.appConfig.Mounts = []appconfig.Mount{
					{
						Source:      m[3], // last part of path
						Destination: m[2], // full path
					},
				}
			}
		} else {
			// if the user specified a volume, set it in the app config
			state.appConfig.Mounts = []appconfig.Mount{
				{
					Source:      splittedIDDestOpts[0],
					Destination: splittedIDDestOpts[1],
				},
			}

			if len(splittedIDDestOpts) > 2 {
				if err := ParseMountOptions(&state.appConfig.Mounts[0], splittedIDDestOpts[2]); err != nil {
					return err
				}
			}
		}
	}

	// Apply the target after scanning. A saved target counts as a build
	// strategy and would skip Dockerfile detection on a manifest rescan.
	if build := state.appConfig.Build; build != nil && flag.IsSpecified(ctx, "build-target") {
		// Framework callbacks can use or create a Dockerfile without listing it in the scan.
		implicit := len(state.appConfig.BuildStrategies()) == 0 && imgsrc.ResolveDockerfile(state.workingDir) != ""
		if implicit || build.Dockerfile != "" || build.DockerBuildTarget != "" {
			build.DockerBuildTarget = flag.GetString(ctx, "build-target")
		}
	}

	if err := state.writeConfig(ctx); err != nil {
		return err
	}

	// Add secrets to the app
	if secretsFlag := flag.GetStringArray(ctx, "secret"); len(secretsFlag) > 0 {
		secrets := make(map[string]string, len(secretsFlag))
		for _, secret := range secretsFlag {
			kv := strings.SplitN(secret, "=", 2)
			if len(kv) != 2 {
				return fmt.Errorf("invalid secret format: %s, expected NAME=VALUE", secret)
			}
			key := strings.TrimSpace(kv[0])
			value := strings.TrimSpace(kv[1])
			secrets[key] = value
		}

		if err := appsecrets.Update(ctx, flapsClient, state.appConfig.AppName, secrets, nil); err != nil {
			return err
		}
	}

	if dbErr != nil {
		hint := "Run " + deployHint(state.workingDir, state.configPath)
		if state.sourceInfo != nil && state.sourceInfo.DeployFromWorkspaceRoot {
			hint = state.workspaceDeployHint()
		}

		return fmt.Errorf("app %s was created, but provisioning failed:\n%w\n`fly deploy` won't retry these provisioning steps. Finish them before deploying, or deploy now without them.\n%s", state.Plan.AppName, dbErr, hint)
	}

	if state.sourceInfo != nil {
		if state.appConfig.Deploy != nil && state.appConfig.Deploy.SeedCommand != "" {
			ctx = appconfig.WithSeedCommand(ctx, state.appConfig.Deploy.SeedCommand)
		}

		if err := state.firstDeploy(ctx); err != nil {
			return err
		}
	} else {
		warnUnsavedBuildFlags(ctx)
	}

	return nil
}

func (state *launchState) confirmManagedPostgresCreation(ctx context.Context, createdAppName, planStep string) error {
	if !state.willCreateManagedPostgresCluster(planStep) {
		return nil
	}

	io := iostreams.FromContext(ctx)
	if !io.IsInteractive() || flag.GetYes(ctx) {
		// Nobody is asked, so at least say what this costs. Scripts and
		// coding agents see this.
		notice := state.managedPostgresCreationNotice() + " Creating it without asking."
		if planStep == "" && !explicitlyManagedPostgres(ctx) {
			notice += " Pass --no-db to launch without a database, or --db=upg for Unmanaged Postgres instead."
		}
		fmt.Fprintln(io.ErrOut, notice)

		return nil
	}

	var selectedIndex int
	if err := prompt.Select(ctx, &selectedIndex, state.managedPostgresCreationPrompt(), "",
		"Yes, proceed and create the MPG cluster",
		"No, launch the app without the MPG cluster",
		"No, cancel this launch and let me start over",
	); err != nil {
		return err
	}

	switch selectedIndex {
	case 0:
		return nil
	case 1:
		state.launchWithoutManagedPostgresCluster()

		return nil
	}

	if createdAppName != "" {
		fmt.Fprintf(io.Out, "Deleting app %s...\n", createdAppName)
		if err := flapsutil.ClientFromContext(ctx).DeleteApp(ctx, createdAppName); err != nil {
			return fmt.Errorf("launch canceled, but failed to delete app %s: %w", createdAppName, err)
		}
		fmt.Fprintf(io.Out, "Deleted app %s\n", createdAppName)
	}

	return errors.New("launch canceled")
}

// explicitlyManagedPostgres reports whether --db asked for Managed Postgres by
// name, so there's no point suggesting how to avoid it.
func explicitlyManagedPostgres(ctx context.Context) bool {
	switch flag.GetString(ctx, "db") {
	case "mpg", "managed":
		return true
	}

	return false
}

func (state *launchState) launchWithoutManagedPostgresCluster() {
	state.Plan.Postgres.ManagedPostgres = nil
}

func (state *launchState) managedPostgresCreationPrompt() string {
	return state.managedPostgresCreationNotice() + " How would you like to proceed?"
}

// managedPostgresCreationNotice says which Managed Postgres cluster the launch
// will create and what it costs.
func (state *launchState) managedPostgresCreationNotice() string {
	pgPlan := state.Plan.Postgres.ManagedPostgres
	dbName := pgPlan.GetDbName(state.Plan)
	region := pgPlan.GetRegion(state.Plan)

	if planDetails, ok := mpg.MPGPlans[pgPlan.Plan]; ok {
		return fmt.Sprintf("This launch will create a new Managed Postgres database, %q, on the %s plan ($%d/mo) in %s. This is an additional paid resource.",
			dbName, planDetails.Name, planDetails.PricePerMo, region)
	}

	return fmt.Sprintf("This launch will create a new Managed Postgres database, %q, on plan %s in %s. This is an additional paid resource.",
		dbName, pgPlan.Plan, region)
}

func (state *launchState) willCreateManagedPostgresCluster(planStep string) bool {
	return state.Plan.Postgres.ManagedPostgres != nil &&
		state.Plan.Postgres.ManagedPostgres.ClusterID == "" &&
		(planStep == "" || planStep == "postgres")
}

func ParseMountOptions(mount *appconfig.Mount, options string) error {
	if options == "" {
		return nil
	}

	pairs := strings.SplitSeq(options, ",")
	for pair := range pairs {
		kv := strings.SplitN(pair, "=", 2)
		if len(kv) != 2 {
			return fmt.Errorf("invalid mount option: %s", pair)
		}
		key := strings.TrimSpace(kv[0])
		value := strings.TrimSpace(kv[1])

		switch key {
		case "initial_size":
			mount.InitialSize = value
		case "snapshot_retention":
			ret, err := strconv.Atoi(value)
			if err != nil {
				return fmt.Errorf("invalid value for snapshot_retention: %s", value)
			}
			mount.SnapshotRetention = &ret
		case "scheduled_snapshots":
			ret, err := strconv.ParseBool(value)
			if err != nil {
				return fmt.Errorf("invalid value for scheduled_snapshots: %s", value)
			}
			mount.ScheduledSnapshots = &ret
		case "auto_extend_size_threshold":
			threshold, err := strconv.Atoi(value)
			if err != nil {
				return fmt.Errorf("invalid value for auto_extend_size_threshold: %s", value)
			}
			mount.AutoExtendSizeThreshold = threshold
		case "auto_extend_size_increment":
			mount.AutoExtendSizeIncrement = value
		case "auto_extend_size_limit":
			mount.AutoExtendSizeLimit = value
		default:
			return fmt.Errorf("unknown mount option: %s", key)
		}
	}

	return nil
}

// Apply the freestanding Guest fields to the appConfig's Compute field
// This is temporary, but allows us to start using Compute-based plans in flyctl *now* while the UI catches up in time.
func (state *launchState) updateComputeFromDeprecatedGuestFields(ctx context.Context) error {
	if len(state.Plan.Compute) != 0 {
		// If the UI returns a compute field, then we don't need to do any forward-compat patching.
		return nil
	}
	// Fallback for versions of the UI that don't support a Compute field in the Plan.

	defer func() {
		// Set the plan's compute field to the calculated compute field.
		// This makes sure that code expecting a compute definition in the plan is able to find it
		// (and that it's up-to-date)
		state.Plan.Compute = state.appConfig.Compute
	}()

	if compute := state.appConfig.ComputeForGroup(state.appConfig.DefaultProcessName()); compute != nil {
		applyGuestToCompute(compute, state.Plan.Guest())
	} else {
		state.appConfig.Compute = append(state.appConfig.Compute, guestToCompute(state.Plan.Guest()))
	}

	return nil
}

// memoryEquals reports whether a fly.toml `memory` value is mb megabytes.
func memoryEquals(memory string, mb int) bool {
	parsed, err := helpers.ParseSize(memory, units.RAMInBytes, units.MiB)
	return err == nil && parsed == mb
}

// updateConfig populates the appConfig with the plan's values
func (state *launchState) updateConfig(ctx context.Context) {
	appConfig := state.appConfig
	env := state.env
	plan := state.Plan

	if plan == nil {
		return
	}

	appConfig.AppName = plan.AppName
	appConfig.PrimaryRegion = plan.RegionCode
	if env != nil {
		appConfig.SetEnvVariables(env)
	}

	appConfig.Compute = plan.Compute
	state.applyPlanCompute(appConfig)

	if plan.HttpServicePort != 0 {
		if appConfig.HTTPService == nil {
			appConfig.HTTPService = &appconfig.HTTPService{
				ForceHTTPS:         true,
				AutoStartMachines:  new(true),
				AutoStopMachines:   new(launchAutoStop(ctx, appConfig)),
				MinMachinesRunning: new(0),
				Processes:          []string{"app"},
			}
		}
		appConfig.HTTPService.InternalPort = plan.HttpServicePort
	} else {
		appConfig.HTTPService = nil
	}
}

func launchAutoStop(ctx context.Context, cfg *appconfig.Config) fly.MachineAutostop {
	switch flag.GetString(ctx, "auto-stop") {
	case "off":
		return fly.MachineAutostopOff
	case "suspend":
		// Prefer stop if any VM has a GPU or more than 2 GiB of memory.
		for _, compute := range cfg.Compute {
			if compute == nil {
				continue
			}
			guest, err := cfg.GuestForCompute(compute)
			if err != nil || guest.GPUKind != "" || guest.GPUs > 0 || guest.MemoryMB > 2048 {
				return fly.MachineAutostopStop
			}
		}

		return fly.MachineAutostopSuspend
	default:
		return fly.MachineAutostopStop
	}
}

// The plan describes the default group. A size preset already supplies CPU
// and memory defaults. Writing them back as overrides would pin those values
// even after the user changes size.
func (state *launchState) applyPlanCompute(cfg *appconfig.Config) {
	p := state.Plan
	defaultCompute := cfg.ComputeForGroup("")
	updateExistingMemory(defaultCompute, state.originalCompute, p.MemoryMB)

	for _, compute := range cfg.Compute {
		if compute == nil {
			continue
		}
		preset := fly.MachinePresets[compute.Size]
		if preset != nil && compute != defaultCompute {
			continue
		}
		if preset == nil && compute.MachineGuest == nil {
			continue
		}

		setKind := p.CPUKind != "" && (preset == nil || p.CPUKind != preset.CPUKind)
		setCPUs := p.CPUs != 0 && (preset == nil || p.CPUs != preset.CPUs)
		if (setKind || setCPUs) && compute.MachineGuest == nil {
			compute.MachineGuest = &fly.MachineGuest{}
		}
		if setKind && compute.CPUKind == "" {
			compute.CPUKind = p.CPUKind
		}
		if setCPUs && compute.CPUs == 0 {
			compute.CPUs = p.CPUs
		}

		mb := p.MemoryMB
		if compute != defaultCompute && state.otherGroupMemoryMB != nil {
			mb = *state.otherGroupMemoryMB
		}
		if mb == 0 || compute.Memory != "" || explicitMemoryMB(compute) != 0 {
			continue
		}
		if preset != nil && mb == preset.MemoryMB {
			continue
		}
		compute.Memory = memoryString(mb)
	}
}

func explicitMemoryMB(c *appconfig.Compute) int {
	if c == nil || c.MachineGuest == nil {
		return 0
	}
	return c.MemoryMB
}

func memoryEdited(c, original *appconfig.Compute) bool {
	return c != nil && original != nil &&
		(c.Memory != original.Memory || explicitMemoryMB(c) != explicitMemoryMB(original))
}

// Apply vm_memory even when memory is the only field in [[vm]].
// Leave explicit edits to the compute's own memory keys alone.
func updateExistingMemory(c, original *appconfig.Compute, mb int) {
	if c == nil || c.Memory == "" || mb == 0 {
		return
	}
	if memoryEdited(c, original) {
		return
	}

	// Older launch configs also have memory_mb, which wins on deploy.
	// Keep both keys unless the plan changes the effective memory.
	if explicitMemoryMB(c) != 0 {
		if c.MemoryMB == mb {
			return
		}
		c.MemoryMB = 0
	}
	if !memoryEquals(c.Memory, mb) {
		c.Memory = memoryString(mb)
	}
}

// appNameIsDerived reports whether the plan's app name was derived from the
// directory rather than chosen by the user (--name, fly.toml, the web UI).
func appNameIsDerived(source *launchPlanSource) bool {
	return source != nil && source.appNameSource == appNameDerivedFromDir
}

// findFreeAppName returns prefix plus a random suffix that isn't taken.
func findFreeAppName(ctx context.Context, prefix string) (string, bool) {
	b := haikunator.Haikunator().Delimiter("-")
	prefix = b.TrimSuffix(prefix)
	if prefix != "" {
		prefix += "-"
	}
	for i := 0; i < 4; i++ {
		name := prefix + b.String()
		if taken, err := appNameTaken(ctx, name); err == nil && !taken {
			return name, true
		}
	}

	return "", false
}

func (state *launchState) appNameSource() string {
	if state.PlanSource != nil && state.PlanSource.appNameSource != "" {
		return state.PlanSource.appNameSource
	}
	return "launch plan"
}

// createApp creates the fly.io app for the plan
func (state *launchState) createApp(ctx context.Context) (*fly.App, error) {
	org, err := state.orgCompact(ctx)
	if err != nil {
		return nil, err
	}

	appCtx := requestauth.WithOrganizations(ctx, org.InternalNumericID)
	// A 502 or 503 can hide a successful create. Replaying the POST
	// could turn our own success into a name conflict.
	createCtx := fly.WithoutHTTPRetries(appCtx)
	preflightLaunchPhase(ctx, "create requested")
	app, err := flapsutil.CreateApp(createCtx, flaps.CreateAppRequest{
		Name: state.Plan.AppName,
		Org:  org.Slug,
	}, state.appNameSource())
	preflightLaunchPhase(ctx, "create returned")
	if flaps.IsNameTakenError(err) && appNameIsDerived(state.PlanSource) {
		// A fast name check can miss an app we can deploy to. Give it the
		// normal replication wait before creating a second app.
		if state.tentativeAppName {
			_, lookupErr := flapsutil.ClientFromContext(ctx).GetApp(ctx, state.Plan.AppName)
			switch {
			case lookupErr == nil:
				if err := confirmNewApp(ctx, state.Plan.AppName); err != nil {
					return nil, err
				}
			case errors.Is(lookupErr, flaps.ErrFlapsNotFound):
				// We still can't tell whether the app is ours. Only create
				// a different app if the user explicitly asks for one.
				err = flyerr.WithSuggestion(err, "App names are unique across Fly.io. To create a new app, pass --generate-name or choose another name with --name.")
				if !iostreams.FromContext(ctx).IsInteractive() || env.IsCI() {
					return nil, err
				}
				confirmed, promptErr := prompt.Confirmf(ctx, "The name %q is taken, but we couldn't find the app. Create a new app with a generated name?", state.Plan.AppName)
				if promptErr != nil {
					return nil, promptErr
				}
				if !confirmed {
					return nil, err
				}
			case !flapsutil.IsAuthorizationError(lookupErr):
				return nil, lookupErr
			}
		}

		// The name came from the directory, not from the user, and app names
		// are global: pick a free one instead of failing the launch.
		if name, ok := findFreeAppName(flaps.WithAppNameCheck(ctx), state.Plan.AppName); ok {
			fmt.Fprintf(iostreams.FromContext(ctx).ErrOut,
				"App name %q is already taken, so this app is called %q instead. Use --name to choose one.\n",
				state.Plan.AppName, name)
			if pg := state.Plan.Postgres.FlyPostgres; pg != nil && pg.AppName == state.Plan.AppName+"-db" {
				pg.AppName = name + "-db"
			}
			if pg := state.Plan.Postgres.ManagedPostgres; pg != nil && pg.DbName == state.Plan.AppName+"-db" {
				pg.DbName = name + "-db"
			}
			state.Plan.AppName = name
			state.appConfig.AppName = name
			state.PlanSource.appNameSource = "generated"

			app, err = flapsutil.CreateApp(createCtx, flaps.CreateAppRequest{Name: name, Org: org.Slug}, state.appNameSource())
		}
	}
	if err != nil {
		return nil, err
	}

	if err := flapsutil.WaitForApp(appCtx, app.Name); err != nil {
		return nil, err
	}

	state.appID = fmt.Sprint(app.InternalNumericID)
	state.orgID = fmt.Sprint(app.Organization.InternalNumericID)

	return &fly.App{
		ID:     app.ID,
		Name:   app.Name,
		Status: app.Status,
		Organization: fly.Organization{
			Slug: app.Organization.Slug,
		},
	}, nil
}

// deployHint says where to run the `fly deploy` that finds the fly.toml at
// configPath: with --path or --config, plain `fly deploy` searches the
// current directory. It runs in workingDir, the build context, wherever the
// config lives. Paths stay out of the command, since no quoting is safe in
// every shell (PowerShell expands $ in double quotes, cmd.exe %).
func deployHint(workingDir, configPath string) string {
	dir, err := filepath.Abs(workingDir)
	if err != nil {
		return "`fly deploy`"
	}
	config, err := filepath.Abs(configPath)
	if err != nil {
		return "`fly deploy`"
	}

	hint := "`fly deploy`"
	if cwd, err := os.Getwd(); err != nil || cwd != dir {
		hint += " in " + dir
	}
	if config != filepath.Join(dir, "fly.toml") {
		rel, err := filepath.Rel(dir, config)
		if err != nil {
			rel = config
		}
		hint += configHint(rel)
	}

	return hint
}
