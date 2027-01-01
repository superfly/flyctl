package launch

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"unicode"

	"github.com/samber/lo"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/helpers"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/build/imgsrc"
	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/cmdutil"
	"github.com/superfly/flyctl/internal/command/launch/plan"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/haikunator"
	"github.com/superfly/flyctl/internal/launchdarkly"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/requestauth"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/scanner"
)

// Field names are also trace values. Keep user-supplied values in base.
type recoverableInUiError struct {
	field string
	base  error
}

func (e recoverableInUiError) String() string {
	var flyErr flyerr.GenericErr
	if errors.As(e.base, &flyErr) {
		if flyErr.Descript != "" {
			return fmt.Sprintf("%s\n%s\n", flyErr.Err, flyErr.Descript)
		}
	}

	return e.base.Error()
}

func (e recoverableInUiError) Error() string {
	return e.base.Error()
}

func (e recoverableInUiError) Unwrap() error {
	return e.base
}

// state.go uses this as a sentinel value to indicate that a value was not specified,
// and should therefore be displayed as <unspecified> in the plan display.
// I'd like to move off this in the future, but this is the quick 'n dirty initial path
const recoverableSpecifyInUi = "must be specified in UI"

// Cache values between buildManifest and stateFromManifest
// It's important that we feed the result of buildManifest into stateFromManifest,
// because that prevents the launch-manifest -> edit/save -> launch-from-manifest
// path from going out of sync with the standard launch path.
// Doing this can lead to double-calculation, especially of scanners which could
// have a lot of processing to do. Hence, a cache :)
type planBuildCache struct {
	appConfig  *appconfig.Config
	sourceInfo *scanner.SourceInfo
	// true means we've checked the app name, but not necessarily that it's okay. only that an error, if present, has been flagged already.
	// used to skip double-validating in stateFromManifest
	appNameValidated bool
	tentativeAppName bool // a directory name that may need a deploy prompt on conflict
	warnedNoCcHa     bool // true => We have already warned that deploying ha is impossible for an org with no payment method
	billingChecked   bool // true => buildManifest ran checkBillingStatus; manifests loaded with --from-manifest haven't been checked
}

// managedPostgresEnabled reads the feature flag that lets launch default to
// Managed Postgres. Tests replace it so they don't call LaunchDarkly.
var managedPostgresEnabled = func() (bool, error) {
	ldClient, err := launchdarkly.NewServiceClient()
	if err != nil {
		return false, err
	}

	return ldClient.ManagedPostgresEnabled(), nil
}

func appNameTakenErr(appName string) error {
	return flyerr.GenericErr{
		Err:      fmt.Sprintf("app name %s is already taken", appName),
		Descript: "each Fly.io app must have a unique name",
		Suggest:  "Please specify a different app name with --name",
	}
}

type recoverableErrorBuilder struct {
	canEnterUi bool
	errors     []recoverableInUiError
}

func (r *recoverableErrorBuilder) tryRecover(e error) error {
	var asRecoverableErr recoverableInUiError
	if errors.As(e, &asRecoverableErr) && r.canEnterUi {
		r.errors = append(r.errors, asRecoverableErr)

		return nil
	}

	return e
}

// summary is the problems on one line, for launch metrics: "" for none or a
// nil builder, and cut short past maxSummaryLen.
func (r *recoverableErrorBuilder) summary() string {
	if r == nil {
		return ""
	}

	problems := make([]string, 0, len(r.errors))
	for _, e := range r.errors {
		problems = append(problems, strings.Join(strings.Fields(e.Error()), " "))
	}
	s := strings.Join(problems, "; ")
	if len(s) > maxSummaryLen {
		s = strings.ToValidUTF8(s[:maxSummaryLen], "") + "…"
	}

	return s
}

const maxSummaryLen = 1000

func (r *recoverableErrorBuilder) build() string {
	if len(r.errors) == 0 {
		return ""
	}

	var allErrors strings.Builder
	for _, err := range r.errors {
		fmt.Fprintf(&allErrors, " * %s\n", strings.ReplaceAll(err.String(), "\n", "\n   "))
	}

	return allErrors.String()
}

func buildManifest(ctx context.Context, parentConfig *appconfig.Config, recoverableErrors *recoverableErrorBuilder) (*LaunchManifest, *planBuildCache, error) {
	appConfig, copiedConfig, err := determineBaseAppConfig(ctx)
	if err != nil {
		return nil, nil, err
	}

	// TODO(allison): possibly add some automatic suffixing to app names if they already exist

	read, finish := preflightPlanRead(ctx, "organization")
	org, orgExplanation, err := determineOrg(read, parentConfig)
	if timeout := finish(); timeout != nil {
		return nil, nil, timeout
	}
	billingChecked := false
	if err != nil {
		if err := recoverableErrors.tryRecover(err); err != nil {
			return nil, nil, err
		}
	} else if plan.GetPlanStep(ctx) == "" {
		// Before determineRegion: placements fail for an org that can't run
		// Machines, with an error that doesn't say why.
		canPrompt := recoverableErrors.canEnterUi && !flag.GetYes(ctx)
		preflightLaunchPhase(ctx, "billing")
		if err := checkBillingStatus(ctx, org, canPrompt); err != nil {
			partial := &LaunchManifest{Plan: &plan.LaunchPlan{OrgSlug: org.Slug, FlyctlVersion: buildinfo.Info().Version}}

			return partial, nil, err
		}
		billingChecked = true
	}

	httpServicePort := 8080
	if copiedConfig {
		// Check imported fly.toml is a valid V2 config before creating the app
		if err := appConfig.SetMachinesPlatform(); err != nil {
			return nil, nil, fmt.Errorf("can not use configuration for Fly Launch, check fly.toml: %w", err)
		}
		if service := appConfig.HTTPService; service != nil {
			httpServicePort = service.InternalPort
		} else {
			httpServicePort = 0
		}
	}

	workingDir := flag.GetString(ctx, "path")
	if absDir, err := filepath.Abs(workingDir); err == nil {
		workingDir = absDir
	}
	configPath := filepath.Join(workingDir, appconfig.DefaultConfigFileName)

	var srcInfo *scanner.SourceInfo
	preflightLaunchPhase(ctx, "source")
	srcInfo, appConfig.Build, err = determineSourceInfo(ctx, appConfig, copiedConfig, workingDir)
	if err != nil {
		return nil, nil, err
	}

	// If project commands run before creation, a deploy prompt on conflict
	// would come too late. Standalone plans also need the normal wait.
	fastCheck := plan.GetPlanStep(ctx) == "" && !noCreateApp(ctx) && !flag.GetBool(ctx, "manifest") &&
		(srcInfo == nil || (srcInfo.PreLaunchCallback == nil && len(srcInfo.PreLaunchCommands) == 0))
	read, finish = preflightPlanRead(ctx, "app name")
	appName, appNameExplanation, err := determineAppName(read, parentConfig, appConfig, configPath, fastCheck)
	if timeout := finish(); timeout != nil {
		return nil, nil, timeout
	}
	if err != nil {
		if err := recoverableErrors.tryRecover(err); err != nil {
			return nil, nil, err
		}
	}

	compute, computeExplanation, err := determineCompute(ctx, appConfig, srcInfo)
	if err != nil {
		if err := recoverableErrors.tryRecover(err); err != nil {
			return nil, nil, err
		}
	}

	// HACK: This is a temporary solution to work around the fact that the UI doesn't
	//       understand the "compute" field. We want to move towards supporting the
	//       full compute definition at some point.
	appConfig.Compute = compute
	fakeDefaultMachine, err := appConfig.PreviewMachineConfig(ctx, appConfig.DefaultProcessName())
	if err != nil {
		return nil, nil, err
	}
	guest := fakeDefaultMachine.Guest

	// If the plan already needs the UI, resolve the problems together.
	// The organization or compute used for placement may be a placeholder.
	canOfferAlternative := len(recoverableErrors.errors) == 0
	read, finish = preflightPlanRead(ctx, "placement")
	regionCode, regionExplanation, err := determineRegion(read, appConfig, org, guest, canOfferAlternative)
	if timeout := finish(); timeout != nil {
		return nil, nil, timeout
	}
	if err != nil {
		if err := recoverableErrors.tryRecover(err); err != nil {
			// Return a partial manifest so that metrics events
			// carry org/app context even on early failures.
			partial := &LaunchManifest{
				Plan: &plan.LaunchPlan{
					AppName:       appName,
					OrgSlug:       org.Slug,
					RegionCode:    regionCode,
					FlyctlVersion: buildinfo.Info().Version,
				},
			}
			if srcInfo != nil {
				partial.Plan.ScannerFamily = srcInfo.Family
			}

			return partial, nil, err
		}
	}

	// TODO: Determine databases requested by the sourceInfo, and add them to the plan.

	lp := &plan.LaunchPlan{
		AppName:          appName,
		OrgSlug:          org.Slug,
		RegionCode:       regionCode,
		HighAvailability: flag.GetBool(ctx, "ha"),
		Compute:          compute,
		CPUKind:          guest.CPUKind,
		CPUs:             guest.CPUs,
		MemoryMB:         guest.MemoryMB,
		VmSize:           guest.ToSize(),
		HttpServicePort:  httpServicePort,
		Postgres:         plan.PostgresPlan{},
		Redis:            plan.RedisPlan{},
		GitHubActions:    plan.GitHubActionsPlan{},
		FlyctlVersion:    buildinfo.Info().Version,
	}

	planSource := &launchPlanSource{
		appNameSource:  appNameExplanation,
		regionSource:   regionExplanation,
		orgSource:      orgExplanation,
		computeSource:  computeExplanation,
		postgresSource: "not requested",
		redisSource:    "not requested",
		tigrisSource:   "not requested",
		sentrySource:   "not requested",
	}

	buildCache := &planBuildCache{
		appConfig:        appConfig,
		sourceInfo:       srcInfo,
		appNameValidated: true, // validated in determineAppName
		tentativeAppName: fastCheck && appNameExplanation == appNameDerivedFromDir && !flag.GetYes(ctx),
		warnedNoCcHa:     false,
		billingChecked:   billingChecked,
	}

	buildCache.validateHighAvailability(ctx, lp, org.Billable)

	if srcInfo != nil {
		lp.ScannerFamily = srcInfo.Family
	}

	// Postgres is planned outside the srcInfo check: --db must be honored
	// even when the scanner found nothing to launch.
	if err := planPostgres(ctx, lp, planSource, srcInfo, regionCode); err != nil {
		return nil, nil, err
	}

	if srcInfo != nil {
		const scannerSource = "determined from app source"
		if !flag.GetBool(ctx, "no-redis") && srcInfo.RedisDesired {
			lp.Redis = plan.DefaultRedis(lp)
			planSource.redisSource = scannerSource
		}
		if !flag.GetBool(ctx, "no-object-storage") && srcInfo.ObjectStorageDesired {
			lp.ObjectStorage = plan.DefaultObjectStorage(lp)
			planSource.tigrisSource = scannerSource
		}
		if srcInfo.Port != 0 && (!copiedConfig || appConfig.HTTPService != nil) {
			lp.HttpServicePort = srcInfo.Port
			lp.HttpServicePortSetByScanner = true
		}
		lp.Runtime = srcInfo.Runtime
	}

	appConfig.AppName = lp.AppName

	m := &LaunchManifest{Plan: lp, PlanSource: planSource, Config: appConfig}
	if flag.GetBool(ctx, "manifest") && srcInfo != nil && srcInfo.DockerfilePath != "" {
		m.Dockerfile = &dockerfilePlan{Target: flag.GetString(ctx, "build-target"), CopiedConfig: copiedConfig}
		if port := flag.GetInt(ctx, "internal-port"); port > 0 {
			lp.HttpServicePort = port
			lp.HttpServicePortSetByScanner = false
		} else if lp.HttpServicePortSetByScanner {
			m.Dockerfile.ScannedPort = lp.HttpServicePort
		}
		if volumes := flag.GetStringSlice(ctx, "volume"); len(volumes) > 0 {
			m.Dockerfile.Volume = volumes[0]
		}
	}

	return m, buildCache, nil
}

// planPostgres adds Postgres to the plan when the scanner wants it or the
// --db flag forces it. The flag is checked even when srcInfo is nil (the
// scanner found no runtime and no Dockerfile), so `fly launch --db=mpg` in
// a blank directory still plans a database instead of silently dropping
// the request.
func planPostgres(ctx context.Context, lp *plan.LaunchPlan, planSource *launchPlanSource, srcInfo *scanner.SourceInfo, regionCode string) error {
	rawDB := flag.GetString(ctx, "db")
	dbFlag, dbFlagOK := plan.NormalizeDBFlag(rawDB)
	if !dbFlagOK {
		return fmt.Errorf("invalid value %q for --db flag", rawDB)
	}

	// Only an omitted value leaves the choice to the scanner. An explicit
	// false, no or 0 normalizes to "" but opts out just like --no-db.
	scannerWantsPostgres := rawDB == "" && srcInfo != nil && !flag.GetBool(ctx, "no-db") &&
		srcInfo.DatabaseDesired == scanner.DatabaseKindPostgres
	if dbFlag == "" && !scannerWantsPostgres {
		return nil
	}

	// The feature flag only chooses the default provider.
	var mpgEnabled bool
	var err error
	if dbFlag == "" || dbFlag == "true" {
		mpgEnabled, err = managedPostgresEnabled()
		if err != nil {
			return err
		}
	}

	lp.Postgres, err = plan.DefaultPostgres(ctx, lp, mpgEnabled)
	if err != nil {
		return err
	}

	if dbFlag != "" {
		planSource.postgresSource = "forced by --db flag"
	} else {
		planSource.postgresSource = "determined from app source"
	}

	followManagedPostgresRegion(lp, planSource, regionCode)

	return nil
}

// A visible app warrants a deploy prompt. A 404 lets the caller skip a
// duplicate availability check, but creation can still report a conflict.
func nudgeTowardsDeploy(ctx context.Context, appName string) (taken bool, free bool, err error) {
	if flag.GetYes(ctx) {
		return false, false, nil
	}

	if _, err := flapsutil.ClientFromContext(ctx).GetApp(ctx, appName); err != nil {
		// The user can't see the app. Let them proceed.
		return false, errors.Is(err, flaps.ErrFlapsNotFound), nil
	}

	return true, false, confirmNewApp(ctx, appName)
}

func confirmNewApp(ctx context.Context, appName string) error {
	io := iostreams.FromContext(ctx)
	colorize := io.ColorScheme()
	fmt.Fprintln(io.Out)
	fmt.Fprintf(io.Out, "%s\n", colorize.Yellow(fmt.Sprintf("App '%s' already exists. You can deploy to it using %s.", appName, colorize.Purple("`fly deploy`"))))

	switch confirmed, err := prompt.Confirm(ctx, "Do you still want to launch a new app?"); {
	case err == nil:
		if !confirmed {
			// We've redirected the user to use 'fly deploy'
			// Exit directly with code 0 so this isn't flagged as a failed launch
			os.Exit(0)
		}
	case prompt.IsNonInteractive(err):
		// Plan steps (the deployer) run without a terminal and keep getting a
		// generated name. Anyone else would silently get a second app.
		if plan.GetPlanStep(ctx) != "" {
			return nil
		}

		return prompt.NonInteractiveError(fmt.Sprintf("app %s already exists; to deploy to it, run 'fly deploy'. To launch a new app instead, pass --name with a new name or --generate-name", appName))
	default:
		return err
	}

	return nil
}

func stateFromManifest(ctx context.Context, m LaunchManifest, optionalCache *planBuildCache, recoverableErrors *recoverableErrorBuilder) (*launchState, error) {
	io := iostreams.FromContext(ctx)

	uiexClient := uiexutil.ClientFromContext(ctx)
	read, finish := preflightPlanRead(ctx, "organization details")
	org, err := uiexClient.GetOrganization(read, m.Plan.OrgSlug)
	if timeout := finish(); timeout != nil {
		return nil, timeout
	}
	if err != nil {
		return nil, err
	}

	// A manifest loaded with --from-manifest skipped buildManifest and its
	// billing check, so check here, before warming up a remote builder.
	if plan.GetPlanStep(ctx) == "" && (optionalCache == nil || !optionalCache.billingChecked) {
		canPrompt := recoverableErrors.canEnterUi && !flag.GetYes(ctx)
		preflightLaunchPhase(ctx, "billing")
		if err := checkBillingStatus(ctx, org, canPrompt); err != nil {
			return nil, err
		}
	}

	workingDir, err := filepath.Abs(flag.GetString(ctx, "path"))
	if err != nil {
		return nil, err
	}
	planStep := plan.GetPlanStep(ctx)
	configPath := filepath.Join(workingDir, appconfig.DefaultConfigFileName)
	dest, err := launchConfigDestination(ctx, workingDir)
	if err != nil {
		return nil, err
	}
	if dest != nil {
		// Use the same resolved file for validation, deploy and its -c hint.
		configPath = dest.path
	}

	// A tentative directory name can still redirect the user to deploy.
	// Let deploy provision the builder on demand for those launches.
	tentative := optionalCache != nil && optionalCache.tentativeAppName
	// Explicit replacement belongs to the deploy, once it selects a builder.
	if !tentative && !flag.GetBool(ctx, "no-deploy") && !flag.GetRecreateBuilder(ctx) {
		// TODO: determine if eager remote builder is still required here
		go imgsrc.EagerlyEnsureRemoteBuilder(ctx, org)
	}

	var (
		appConfig        *appconfig.Config
		copiedConfig     bool
		warnedNoCcHa     bool
		appNameValidated bool
	)
	if optionalCache != nil {
		appConfig = optionalCache.appConfig
		warnedNoCcHa = optionalCache.warnedNoCcHa
		appNameValidated = optionalCache.appNameValidated
	} else {
		appConfig, copiedConfig, err = determineBaseAppConfig(ctx)
		if err != nil {
			return nil, err
		}

		if copiedConfig {
			// Check imported fly.toml is a valid V2 config before creating the app
			if err := appConfig.SetMachinesPlatform(); err != nil {
				return nil, fmt.Errorf("can not use configuration for Fly Launch, check fly.toml: %w", err)
			}
		}
	}

	var envVars map[string]string
	envFlags := flag.GetStringArray(ctx, "env")
	if len(envFlags) > 0 {
		envVars, err = cmdutil.ParseKVStringsToMap(envFlags)
		if err != nil {
			return nil, fmt.Errorf("failed parsing --env flags: %w", err)
		}
	}

	// We don't check the app name being taken unless we can go to the UI, because
	// it'll fail when creating the app *anyway*, so unless you can use the UI it'll be the same result.
	if recoverableErrors.canEnterUi && !appNameValidated {
		taken, err := appNameTaken(ctx, m.Plan.AppName)
		if err != nil {
			return nil, flyerr.GenericErr{
				Err:     "unable to determine app name availability",
				Suggest: "Please try again in a minute",
			}
		}
		if taken {
			err := recoverableErrors.tryRecover(recoverableInUiError{"app_name", appNameTakenErr(m.Plan.AppName)})
			if err != nil {
				return nil, err
			}
			m.PlanSource.appNameSource = recoverableSpecifyInUi
		}
	}

	if planStep == "" || planStep == "create" {
		fmt.Fprintln(io.Out, "Creating app in", workingDir)
	}

	var srcInfo *scanner.SourceInfo
	shouldRescan := m.Plan.ScannerFamily != "" && (planStep == "" || planStep == "generate")
	if !shouldRescan || (optionalCache != nil && optionalCache.sourceInfo != nil) {
		if optionalCache != nil {
			srcInfo = optionalCache.sourceInfo
		}
	} else {
		// A manifest loaded from disk retains its saved app config, but not the
		// scanner result or its approved launch-time callbacks. Rescan the source
		// for a full resume or generate step, where scanner work can run.
		existingPort := m.Plan.HttpServicePort
		if existingPort == 0 {
			existingPort = appConfig.InternalPort()
		}
		// Old manifests don't distinguish a copied fly.toml from a fresh scan.
		if optionalCache != nil && m.Plan.ScannerFamily == "Dockerfile" {
			copiedConfig = true
		}
		rescanPort := false
		if d := m.Dockerfile; d != nil && planStep == "" {
			copiedConfig = d.CopiedConfig
			if !flag.IsSpecified(ctx, "build-target") && d.Target != "" {
				if err := flag.SetString(ctx, "build-target", d.Target); err != nil {
					return nil, err
				}
			}
			// Only replace an unedited scanner port when choosing another target.
			changed := flag.GetString(ctx, "build-target") != d.Target
			rescanPort = changed && d.ScannedPort != 0 && d.ScannedPort == m.Plan.HttpServicePort && !flag.IsSpecified(ctx, "internal-port")
			if rescanPort {
				// Use the same fallback as a direct launch of the new target.
				existingPort = appConfig.InternalPort()
			}
		}
		srcInfo, appConfig.Build, err = determineSourceInfoWithPort(ctx, appConfig, copiedConfig, workingDir, existingPort)
		if err != nil {
			return nil, err
		}

		scannerFamily := ""
		if srcInfo != nil {
			scannerFamily = srcInfo.Family
		}
		if m.Plan.ScannerFamily != scannerFamily {
			got := familyToAppType(scannerFamily)
			expected := familyToAppType(m.Plan.ScannerFamily)

			return nil, fmt.Errorf("launch manifest was created for a %s, but this is a %s", expected, got)
		}
		if rescanPort {
			m.Plan.HttpServicePort = srcInfo.Port
		}
		// Older JavaScript manifests never inferred a Dockerfile mount,
		// and don't say whether the config was copied.
		if optionalCache != nil && m.Dockerfile == nil && srcInfo.DockerfilePath != "" && scannerFamily != "Dockerfile" {
			srcInfo.Volumes = nil
		}
	}

	var originalCompute *appconfig.Compute
	if m.Config != nil {
		originalCompute = m.Config.ComputeForGroup("")
	}

	m.Config = appConfig

	return &launchState{
		originalCompute: originalCompute,
		workingDir:      workingDir,
		configPath:      configPath,
		configDest:      dest,
		LaunchManifest:  m,
		env:             envVars,
		planBuildCache: planBuildCache{
			tentativeAppName: tentative,
			appConfig:        appConfig,
			sourceInfo:       srcInfo,
			warnedNoCcHa:     warnedNoCcHa,
		},
		cache: map[string]any{},
	}, nil
}

// determineBaseAppConfig looks for existing app config, ask to reuse or returns an empty config
// TODO(allison): remove the prompt once we determine the proper default behavior
func determineBaseAppConfig(ctx context.Context) (*appconfig.Config, bool, error) {
	io := iostreams.FromContext(ctx)

	existingConfig := appconfig.ConfigFromContext(ctx)
	if existingConfig != nil {
		colorize := io.ColorScheme()

		if existingConfig.AppName != "" && !flag.IsSpecified(ctx, "copy-config") {
			fmt.Fprintln(io.Out, "An existing fly.toml file was found for app", existingConfig.AppName)
		} else {
			fmt.Fprintln(io.Out, "An existing fly.toml file was found")
		}

		// if --attach is specified, we should return the config as the base config
		attach := flag.GetBool(ctx, "attach")
		// An explicit --config flag means the caller deliberately chose the file
		// (e.g. the deployer passing --config fly.api-server.toml). Treat it as
		// copy-config so we never prompt and never fall back to source scanning.
		explicitConfig := flag.IsSpecified(ctx, "config")
		copyConfig := flag.GetBool(ctx, "copy-config") || attach || explicitConfig
		decided := flag.IsSpecified(ctx, "copy-config") || attach || explicitConfig

		// --yes skips the question below but can't answer it: replacing
		// fly.toml launched a second app named after the directory. Plan
		// steps (the deployer) keep replacing it.
		if !decided && flag.GetYes(ctx) && plan.GetPlanStep(ctx) == "" {
			return nil, false, errors.New("an existing fly.toml was found: pass --copy-config to launch with it, or --copy-config=false to replace it. To deploy the app it describes, run 'fly deploy'")
		}

		if !decided && !flag.GetYes(ctx) {
			var err error
			copyConfig, err = prompt.Confirm(ctx, colorize.Yellow("Would you like to use this fly.toml configuration for this app?"))
			fmt.Fprintln(io.Out)
			switch {
			case prompt.IsNonInteractive(err):
				return nil, false, prompt.NonInteractiveError("--copy-config must be specified when not running interactively: --copy-config launches with the existing fly.toml, --copy-config=false replaces it. To deploy the app it describes, run 'fly deploy'")
			case err != nil:
				return nil, false, err
			}
		}

		if copyConfig {
			return existingConfig, true, nil
		}
	}

	newCfg := appconfig.NewConfig()
	if err := newCfg.SetMachinesPlatform(); err != nil {
		return nil, false, err
	}

	return newCfg, false, nil
}

// App names must consist of only lowercase letters, numbers, and dashes.
// Non-ascii characters are removed.
// Special characters are replaced with dashes, and sequences of dashes are collapsed into one.
func sanitizeAppName(dirName string) string {
	sanitized := make([]rune, 0, len(dirName))
	lastIsUnderscore := false

	for _, c := range dirName {
		if c >= unicode.MaxASCII {
			continue
		}
		if !unicode.IsLetter(c) && !unicode.IsNumber(c) {
			if !lastIsUnderscore {
				sanitized = append(sanitized, '-')
				lastIsUnderscore = true
			}
		} else {
			sanitized = append(sanitized, unicode.ToLower(c))
			lastIsUnderscore = false
		}
	}

	return strings.Trim(string(sanitized), "-")
}

func validateAppName(appName string) error {
	failRegex := regexp.MustCompile(`[^a-z0-9\-]`)
	if failRegex.MatchString(appName) {
		return errors.New("app name must consist of only lowercase letters, numbers, and dashes")
	}

	return nil
}

// appNameDerivedFromDir is the plan source of an app name taken from the
// working directory's name.
const appNameDerivedFromDir = "derived from your directory name"

// determineAppName determines the app name from the config file or directory name
func determineAppName(ctx context.Context, parentConfig *appconfig.Config, appConfig *appconfig.Config, configPath string, fastCheck bool) (string, string, error) {
	delimiter := "-"
	findUniqueAppName := func(prefix string) (string, bool) {
		// Remove any existing haikus so we don't keep adding to the end.
		b := haikunator.Haikunator().Delimiter(delimiter)
		prefix = b.TrimSuffix(prefix)

		if prefix != "" {
			prefix += delimiter
		}
		for i := 1; i < 5; i++ {
			outName := prefix + b.String()
			if taken, _ := appNameTaken(ctx, outName); !taken {
				return outName, true
			}
		}

		return "", false
	}

	// This logic is a little overcomplicated. Essentially, just waterfall down options until one returns a valid name.
	//
	// Get initial name:
	//  1. If we've specified --name, use that name.
	//  2. If we've specified --generate-name, generate a unique name (meaning: jump to step 5)
	//  3. If we've provided an existing config file, use the app name from that.
	//  4. Use the directory name.
	//  5. If none of those sanitize into valid app names, generate one with Haikunator.
	// Ensure valid name:
	//  If the name is already taken, try to generate a unique suffix using Haikunator.
	//  If this fails, return a recoverable error.

	appName := flag.GetString(ctx, "name")
	cause := "specified on the command line"

	if flag.GetBool(ctx, "force-name") {
		if appName == "" {
			return "", "", flyerr.GenericErr{
				Err:     "app name required when using --force-name",
				Suggest: "Specify the app name with the --name flag",
			}
		}

		return appName, cause, nil
	}

	if !flag.GetBool(ctx, "generate-name") {
		// --generate-name wasn't specified, so we try to get a name from the config file or directory name.
		if appName == "" {
			appName = appConfig.AppName
			cause = "from your fly.toml"
		}
		if appName == "" {
			appName = sanitizeAppName(filepath.Base(filepath.Dir(configPath)))
			cause = appNameDerivedFromDir
		}

		if parentConfig != nil && parentConfig.AppName != "" {
			appName = parentConfig.AppName + "-" + appName
			switch cause {
			case "from your fly.toml":
				cause = "from parent name and fly.toml"
			case appNameDerivedFromDir:
				if flag.GetString(ctx, "into") != "" {
					cause = "from parent name and --into"
				} else if flag.GetString(ctx, "from") != "" {
					cause = "from parent name and --from"
				}
			}
		}
	}

	taken := appName == ""

	planStep := plan.GetPlanStep(ctx)
	// A chosen name has no automatic fallback on a creation conflict.
	if fastCheck && (cause == appNameDerivedFromDir || taken) {
		ctx = flaps.WithAppNameCheck(ctx)
	}
	if planStep != "" && planStep != "propose" && planStep != "create" {
		// We're not proposing a plan or creating an app, so we don't need to validate the app name.
		taken = false
	} else {
		// Skip a duplicate availability check after a 404 from the deploy nudge.
		var free bool
		if !taken && !noCreateApp(ctx) {
			var err error
			// If the user can see an app with the same name as what they're about to launch,
			// they *probably* want to deploy to that app instead.
			taken, free, err = nudgeTowardsDeploy(ctx, appName)
			if err != nil {
				return "", recoverableSpecifyInUi, recoverableInUiError{"app_name", fmt.Errorf("failed to validate app name: %w", err)}
			}
		}

		if !taken && !free {
			taken, _ = appNameTaken(ctx, appName)
		}
	}

	if taken {
		var found bool
		appName, found = findUniqueAppName(appName)
		cause = "generated"

		if !found {
			return "", recoverableSpecifyInUi, recoverableInUiError{"app_name", flyerr.GenericErr{
				Err:     "unable to determine app name",
				Suggest: "You can specify the app name with the --name flag",
			}}
		}
	}
	if err := validateAppName(appName); err != nil {
		return "", recoverableSpecifyInUi, recoverableInUiError{"app_name", err}
	}

	return appName, cause, nil
}

// appNameTaken reports whether name is already in use, over the Machines API.
//
// A name held by an app in an organization the user cannot see counts as
// taken: app names are one global namespace, and the API says so rather than
// pretending the name is free.
func appNameTaken(ctx context.Context, name string) (bool, error) {
	client := flapsutil.ClientFromContext(ctx)

	available, err := client.AppNameAvailable(ctx, name)
	if err != nil {
		return false, err
	}

	return !available, nil
}

// determineOrg returns the org specified on the command line, or the personal org if left unspecified
func determineOrg(ctx context.Context, config *appconfig.Config) (*uiex.Organization, string, error) {
	uiexClient := uiexutil.ClientFromContext(ctx)

	if flag.GetBool(ctx, "attach") && config != nil && config.AppName != "" {
		if app, err := flapsutil.ClientFromContext(ctx).GetApp(ctx, config.AppName); err == nil {
			if org, err := uiexutil.AppOrganization(ctx, app); err == nil {
				return org, fmt.Sprintf("from %s app", config.AppName), nil
			}
		}
	}

	orgs, err := uiexClient.ListOrganizations(ctx, false)
	if err != nil {
		return nil, "", err
	}

	bySlug := make(map[string]uiex.Organization, len(orgs))
	for _, o := range orgs {
		bySlug[o.Slug] = o
	}
	byRawSlug := make(map[string]uiex.Organization, len(orgs))
	for _, o := range orgs {
		byRawSlug[o.RawSlug] = o
	}
	byName := make(map[string]uiex.Organization, len(orgs))
	for _, o := range orgs {
		byName[o.Name] = o
	}

	personal, foundPersonal := bySlug["personal"]

	orgRequested := flag.GetOrg(ctx)
	if orgRequested == "" {
		if !foundPersonal {
			if len(orgs) == 0 {
				return nil, "", errors.New("no organizations found. Please create one from your fly dashboard first.")
			} else {
				o := orgs[0]

				return &o, fmt.Sprintf("defaulting to '%s'", o.Slug), nil
			}
		}

		return &personal, "fly launch defaults to the personal org", nil
	}

	org, foundSlug := bySlug[orgRequested]
	if !foundSlug {
		if org, foundName := byName[orgRequested]; foundName {
			return &org, "specified on the command line", nil
		}

		// The personal org's canonical Slug is always "personal", but callers
		// (e.g. the deployer) may supply the real/raw slug (e.g. "lubien-339").
		// Fall back to a RawSlug lookup before giving up.
		if org, foundRawSlug := byRawSlug[orgRequested]; foundRawSlug {
			return &org, "specified on the command line", nil
		}

		if !foundPersonal {
			return nil, "", errors.New("no personal organization found")
		}

		return &personal, recoverableSpecifyInUi, recoverableInUiError{"organization", fmt.Errorf("organization '%s' not found", orgRequested)}
	}

	return &org, "specified on the command line", nil
}

// Aliases for retired regions point directly to their consolidated destinations.
var deprecatedRegionReplacements = map[string]string{
	"atl": "iad",
	"den": "iad",
	"mia": "iad",
	"gdl": "iad",
	"qro": "iad",
	"bos": "iad",
	"phx": "sjc",
	"sea": "sjc",
	"yul": "iad",
	"waw": "fra",
	"mad": "fra",
	"otp": "fra",
	"bog": "sjc",
	"gig": "sjc",
	"scl": "sjc",
	"eze": "sjc",
	"hkg": "sin",
	"bom": "sin",
}

// replaceRetiredRegion returns the region that took over from a retired one.
// It warns on stderr because --manifest and plan steps never print the summary.
func replaceRetiredRegion(ctx context.Context, code string) (string, bool) {
	replacement, ok := deprecatedRegionReplacements[code]
	if ok {
		fmt.Fprintf(iostreams.FromContext(ctx).ErrOut, "Warning: region %s is retired, using %s instead\n", code, replacement)
	}

	return replacement, ok
}

// normalizeLoadedManifest prepares a manifest read from a file. It skipped
// buildManifest and its determineRegion, so it can still name retired regions,
// and a hand-written one may have no plan_source.
func normalizeLoadedManifest(ctx context.Context, m *LaunchManifest) {
	if m.PlanSource == nil {
		m.PlanSource = newDefaultPlanSource("from manifest")
	}

	if m.Plan == nil {
		return
	}

	// Generation can override a saved plan without running buildManifest.
	if plan.GetPlanStep(ctx) == "generate" {
		if org := flag.GetOrg(ctx); org != "" {
			m.Plan.OrgSlug = org
		}
		if app := flag.GetApp(ctx); app != "" && flag.IsSpecified(ctx, "app") {
			m.Plan.AppName = app
			m.PlanSource.appNameSource = "--app"
		}
		if region := flag.GetRegion(ctx); region != "" && flag.IsSpecified(ctx, "region") {
			m.Plan.RegionCode = region
		}
	}

	primaryMoved := false
	if replacement, ok := replaceRetiredRegion(ctx, m.Plan.RegionCode); ok {
		m.PlanSource.regionSource = fmt.Sprintf("from manifest; %s is retired", m.Plan.RegionCode)
		m.Plan.RegionCode = replacement
		primaryMoved = true
	}

	if pg := m.Plan.Postgres.ManagedPostgres; pg != nil {
		if replacement, ok := replaceRetiredRegion(ctx, pg.Region); ok {
			pg.Region = replacement
		}
	}

	if redis := m.Plan.Redis.UpstashRedis; redis != nil {
		moved := primaryMoved
		for i, code := range redis.ReadReplicas {
			if replacement, ok := replaceRetiredRegion(ctx, code); ok {
				redis.ReadReplicas[i] = replacement
				moved = true
			}
		}

		// Moving regions can land a replica on the primary, which Redis
		// rejects, or on another replica.
		if moved {
			redis.ReadReplicas = lo.Without(lo.Uniq(redis.ReadReplicas), m.Plan.RegionCode)
		}
	}
}

// followManagedPostgresRegion launches the app in its Managed Postgres region
// when that differs from the region picked for the app. We offer switching to
// MPG in an interactive session. A region still left for the UI stays that way.
func followManagedPostgresRegion(lp *plan.LaunchPlan, planSource *launchPlanSource, regionCode string) {
	pg := lp.Postgres.ManagedPostgres
	if pg == nil || pg.Region == regionCode {
		return
	}

	lp.RegionCode = pg.Region
	if planSource.regionSource != recoverableSpecifyInUi {
		planSource.regionSource = "chosen for Managed Postgres"
	}
}

// determineRegion returns the region to use for a new app. It uses the
// placements API to find the best region with capacity for the requested
// compute. In order, it tries:
//  1. the region specified on the command line, if specified
//  2. the primary_region field of the config, if one exists
//  3. the best available region (by passing "any" to placements)
func determineRegion(ctx context.Context, config *appconfig.Config, org *uiex.Organization, guest *fly.MachineGuest, canOfferAlternative bool) (string, string, error) {
	regionCode := flag.GetRegion(ctx)
	explanation := "specified on the command line"

	if regionCode == "" {
		regionCode = config.PrimaryRegion
		explanation = "from your fly.toml"
	}

	// Errors name the region as the user gave it, and where: an invalid one is
	// usually a stale primary_region in fly.toml.
	var described string
	if regionCode != "" {
		described = fmt.Sprintf("region %s %s", regionCode, explanation)
	}

	if replacement, ok := replaceRetiredRegion(ctx, regionCode); ok {
		described += fmt.Sprintf(" (retired, using %s)", replacement)
		explanation += fmt.Sprintf("; %s is retired", regionCode)
		regionCode = replacement
	}

	if regionCode == "" {
		regionCode = "any"
		explanation = "this is the fastest region for you"
	}

	nameRegion := func(err error) error {
		if described == "" {
			return err
		}

		return fmt.Errorf("%s: %w", described, err)
	}

	count := uint64(1)
	if flag.GetBool(ctx, "ha") {
		count = 2
	}

	ctx = requestauth.WithOrganizations(ctx, org.InternalNumericID)
	req := flaps.GetPlacementsRequest{
		ComputeRequirements: guest,
		Region:              regionCode,
		Count:               count,
		Org:                 org.Slug,
	}
	flapsClient := flapsutil.ClientFromContext(ctx)
	placements, err := flapsClient.GetPlacements(ctx, &req)
	if err != nil {
		var alt fly.Region
		if canOfferAlternative {
			alt = placementAlternative(ctx, flapsClient, req, org.PaidPlan, err)
		}
		if ctx.Err() != nil {
			return regionCode, "", ctx.Err()
		}
		err = fmt.Errorf("failed to determine region: %w", nameRegion(err))
		if alt.Code == "" {
			return regionCode, recoverableSpecifyInUi, recoverableInUiError{"region", err}
		}

		label := alt.Code
		if alt.Name != "" {
			label = fmt.Sprintf("%s (%s)", alt.Name, alt.Code)
		}
		// A first deploy would override the region launch writes to fly.toml.
		primary := flag.NormalizeRegionList(flag.GetString(ctx, "primary-region"))
		canDeploy := !noCreateApp(ctx) && (flag.GetBool(ctx, "now") || !flag.GetBool(ctx, "no-deploy"))
		switch {
		case canDeploy && primary != "" && primary != alt.Code:
			return regionCode, "", flyerr.WithSuggestion(err, fmt.Sprintf("To launch in %s, remove --primary-region and rerun with --region %s.", label, alt.Code))
		case !launchUiAvailable(ctx):
			err = flyerr.WithSuggestion(err, fmt.Sprintf("To launch in %s, rerun with --region %s.", label, alt.Code))
		default:
			ok, promptErr := prompt.Confirmf(ctx, "Region %s is deprecated. Launch in %s instead?", regionCode, label)
			if promptErr != nil && !prompt.IsNonInteractive(promptErr) {
				return regionCode, "", promptErr
			}
			if promptErr == nil && ok {
				return alt.Code, fmt.Sprintf("chosen instead of deprecated region %s", regionCode), nil
			}
		}

		return regionCode, recoverableSpecifyInUi, recoverableInUiError{"region", err}
	}

	if len(placements) == 0 {
		err := errors.New("no regions with capacity for the requested configuration")

		return regionCode, recoverableSpecifyInUi, recoverableInUiError{"region", nameRegion(err)}
	}

	return placements[0].Region, explanation, nil
}

var regionCodePattern = regexp.MustCompile("^[a-z]{3}$")

// Placements accepts lists and aliases too. Its refusal doesn't name the
// rejected region, so only offer a switch for a single concrete region.
func singlePlacementRegion(code string) bool {
	return code != "any" && code != "usa" && regionCodePattern.MatchString(code)
}

var deprecatedPlacement = regexp.MustCompile("^the requested region is deprecated for placement\\. " +
	"See `fly platform regions` for alternatives(?: or choose ([a-z]{3}) explicitly)?$")

var legacyDeprecatedPlacement = regexp.MustCompile("^Region ([a-z]{3}) is deprecated and cannot have new resources provisioned\\. " +
	"(?:Please consider using an alternate region such as ([a-z]{3})|Please use an alternative region \\(see `fly platform regions`\\)\\.)$")

// The status identifies a placement refusal, but the optional suggestion
// is only in the message. Only use the legacy wording without a status.
func placementRetryRegion(requested string, err error) string {
	// A refusal joined with another failure must not hide that failure.
	var fe *flaps.FlapsError
	for ; err != nil; err = errors.Unwrap(err) {
		if e, ok := err.(*flaps.FlapsError); ok {
			fe = e
			break
		}
	}
	if fe == nil || fe.ResponseStatusCode != http.StatusBadRequest || !singlePlacementRegion(requested) {
		return ""
	}
	var alternate string
	switch code := fe.StatusCode(); {
	case code != nil && *code == "deprecated_region":
		match := deprecatedPlacement.FindStringSubmatch(fe.Error())
		if match == nil {
			return ""
		}
		alternate = match[1]
	case len(fe.ResponseBody) == 0 || (code != nil && *code == ""):
		match := legacyDeprecatedPlacement.FindStringSubmatch(fe.Error())
		if match == nil || match[1] != requested {
			return ""
		}
		alternate = match[2]
	default:
		return ""
	}
	if alternate == "" {
		return "any"
	}
	if alternate == requested || !singlePlacementRegion(alternate) {
		return ""
	}

	return alternate
}

// Check the suggested region (or ask placements to pick one) with the same
// organization, compute and Machine count. If we can't verify it, keep the
// original error and the usual option to fix the plan in the Launch UI.
func placementAlternative(ctx context.Context, client flapsutil.FlapsClient, req flaps.GetPlacementsRequest, paid bool, err error) fly.Region {
	requested := req.Region
	req.Region = placementRetryRegion(requested, err)
	if req.Region == "" {
		return fly.Region{}
	}
	placements, err := client.GetPlacements(ctx, &req)
	if err != nil || len(placements) == 0 {
		return fly.Region{}
	}
	p := placements[0]
	if p.Count < int(req.Count) || (req.Region != "any" && p.Region != req.Region) {
		return fly.Region{}
	}
	if _, retired := deprecatedRegionReplacements[p.Region]; retired || !singlePlacementRegion(p.Region) || p.Region == requested {
		return fly.Region{}
	}

	data, err := client.GetRegions(ctx)
	if err != nil {
		return fly.Region{}
	}
	for _, r := range data.Regions {
		if r.Code == p.Region && !r.Deprecated && (!r.RequiresPaidPlan || paid) {
			return r
		}
	}

	return fly.Region{}
}

// resolveManifestRegion turns the region of a manifest loaded from a file, or
// set by --region on `fly launch plan generate`, into one new apps can use.
// These skip determineRegion, so "any" (what placements takes for "the best
// region"), an empty region, or a retired one like qro reached the plan as is,
// and launch failed with "region any not found". "any" and an empty region
// become the nearest region; a retired one becomes its replacement, or the
// closest region still open to new apps.
func resolveManifestRegion(ctx context.Context, p *plan.LaunchPlan) error {
	code := flag.NormalizeRegion(p.RegionCode)
	if replacement, ok := deprecatedRegionReplacements[code]; ok {
		p.RegionCode = replacement
		return nil
	}

	regionData, err := flapsutil.ClientFromContext(ctx).GetRegions(ctx)
	if err != nil {
		if code != "" && code != "any" {
			return nil // keep the region as is rather than fail on the lookup
		}
		return fmt.Errorf("failed to look up the nearest region: %w", err)
	}

	resolved, err := resolveRegionCode(code, regionData)
	if err != nil {
		return err
	}
	p.RegionCode = resolved

	return nil
}

func resolveRegionCode(code string, regionData *flaps.RegionData) (string, error) {
	lookup := code
	if lookup == "" || lookup == "any" {
		lookup = regionData.Nearest
	}

	for _, r := range regionData.Regions {
		if r.Code != lookup {
			continue
		}
		if !r.Deprecated {
			return r.Code, nil
		}
		if closest := closestOpenRegion(r, regionData.Regions); closest != "" {
			return closest, nil
		}
	}

	return "", fmt.Errorf("region %q can't be used for new apps. Use a region from `fly platform regions`", code)
}

// closestOpenRegion returns the region nearest to from, as the crow flies, that
// isn't deprecated.
func closestOpenRegion(from fly.Region, regions []fly.Region) string {
	best, bestDist := "", math.Inf(1)
	for _, r := range regions {
		if r.Deprecated {
			continue
		}
		dLat := float64(r.Latitude - from.Latitude)
		dLon := float64(r.Longitude-from.Longitude) * math.Cos(float64(from.Latitude)*math.Pi/180)
		if dist := dLat*dLat + dLon*dLon; dist < bestDist {
			best, bestDist = r.Code, dist
		}
	}

	return best
}

// Applies the fields of the guest to the provided compute.
// Ignores the guest's kernel arguments, host dedication, and GPU config,
// leaving whatever the given compute originally had.
//
// This is because this function is meant for backwards compatibility with
// the Web UI's guest definition, which doesn't have these fields.
func applyGuestToCompute(c *appconfig.Compute, g *fly.MachineGuest) {
	for k, v := range fly.MachinePresets {
		if reflect.DeepEqual(*v, *g) {
			c.MachineGuest = nil
			c.Memory = ""
			c.Size = k

			return
		}
	}

	originalGuest := c.MachineGuest
	clonedGuest := helpers.Clone(g)
	c.MachineGuest = clonedGuest

	c.Memory = memoryString(g.MemoryMB)
	c.MemoryMB = 0

	// Restore original values for fields the Web UI does not return
	if originalGuest != nil {
		c.KernelArgs = originalGuest.KernelArgs
		c.GPUs = originalGuest.GPUs
		c.HostDedicationID = originalGuest.HostDedicationID
	}
}

// memoryString canonicalizes megabytes to a human-readable memory string
// ("1gb", "512mb") for fly.toml's `memory` key.
func memoryString(mb int) string {
	if mb%1024 == 0 {
		return fmt.Sprintf("%dgb", mb/1024)
	}
	return fmt.Sprintf("%dmb", mb)
}

func guestToCompute(g *fly.MachineGuest) *appconfig.Compute {
	var c appconfig.Compute
	applyGuestToCompute(&c, g)

	return &c
}

// determineCompute returns the guest type to use for a new app.
// Currently, it defaults to shared-cpu-1x
func determineCompute(ctx context.Context, config *appconfig.Config, srcInfo *scanner.SourceInfo) ([]*appconfig.Compute, string, error) {
	if len(config.Compute) > 0 {
		return config.Compute, "from your fly.toml", nil
	}

	def := helpers.Clone(fly.MachinePresets["shared-cpu-1x"])
	def.MemoryMB = 1024
	reason := "most apps need about 1GB of RAM"

	guest, err := flag.GetMachineGuest(ctx, helpers.Clone(def))
	if err != nil {
		return []*appconfig.Compute{guestToCompute(def)}, recoverableSpecifyInUi, recoverableInUiError{"compute", err}
	}

	if def.CPUs != guest.CPUs || def.CPUKind != guest.CPUKind || def.MemoryMB != guest.MemoryMB {
		reason = "specified on the command line"
	}

	return []*appconfig.Compute{guestToCompute(guest)}, reason, nil
}

// validateHighAvailability reports whether the plan's high availability setting
// is possible for the org, warning the first time it isn't.
func (c *planBuildCache) validateHighAvailability(ctx context.Context, p *plan.LaunchPlan, billable bool) bool {
	valid := planValidateHighAvailability(ctx, p, billable, !c.warnedNoCcHa)
	if !valid {
		c.warnedNoCcHa = true
	}

	return valid
}

// noPaymentMethodHANotice is printed when launch turns off high availability
// for an org with no payment method. It names `fly scale count` without a
// count or group: the right arguments depend on the app's process groups.
const noPaymentMethodHANotice = "This organization has no payment method, so high availability is turned off. To run more Machines later, see `fly scale count`."

func planValidateHighAvailability(ctx context.Context, p *plan.LaunchPlan, billable, print bool) bool {
	if !billable && p.HighAvailability {
		if print {
			fmt.Fprintln(iostreams.FromContext(ctx).ErrOut, noPaymentMethodHANotice)
		}

		return false
	}

	return true
}
