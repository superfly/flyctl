package launch

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/samber/lo"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/helpers"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command/launch/plan"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/metrics"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

// Let's *try* to keep this struct backwards-compatible as we change it
type launchPlanSource struct {
	appNameSource  string
	regionSource   string
	orgSource      string
	computeSource  string
	postgresSource string
	redisSource    string
	tigrisSource   string
	sentrySource   string
}

// newDefaultPlanSource creates a launchPlanSource with all fields set to the provided source description
func newDefaultPlanSource(source string) *launchPlanSource {
	return &launchPlanSource{
		appNameSource:  source,
		regionSource:   source,
		orgSource:      source,
		computeSource:  source,
		postgresSource: source,
		redisSource:    source,
		tigrisSource:   source,
		sentrySource:   source,
	}
}

// Keep Dockerfile scan inputs separate from [build]. Setting a build
// strategy before the rescan would skip framework detection.
type dockerfilePlan struct {
	Target       string `json:"target,omitempty"`
	CopiedConfig bool   `json:"copied_config,omitempty"`
	ScannedPort  int    `json:"scanned_port,omitempty"`
	Volume       string `json:"volume,omitempty"`
}

type LaunchManifest struct {
	Plan       *plan.LaunchPlan  `json:"plan,omitempty"`
	PlanSource *launchPlanSource `json:"plan_source,omitempty"`
	Config     *appconfig.Config `json:"config,omitempty"`
	Dockerfile *dockerfilePlan   `json:"dockerfile,omitempty"`
}

type launchState struct {
	workingDir string
	configPath string
	configDest *configDestination
	LaunchManifest
	env map[string]string
	planBuildCache
	cache map[string]any

	// Keep the manifest's default VM for comparison even when plan generate
	// reads a fly.toml written by a previous run.
	originalCompute *appconfig.Compute

	// A manifest edit shown in the UI only sizes the default group.
	otherGroupMemoryMB *int

	// appID and orgID are the internal numeric IDs of the app and org, for use
	// in metrics reporting. orgID is set as soon as the org is looked up, appID
	// once createApp succeeds.
	appID string
	orgID string
}

func cacheGrab[T any](cache map[string]any, key string, cb func() (T, error)) (T, error) {
	if val, ok := cache[key]; ok {
		return val.(T), nil
	}
	val, err := cb()
	if err != nil {
		return val, err
	}
	cache[key] = val

	return val, nil
}

func (state *launchState) orgCompact(ctx context.Context) (*uiex.Organization, error) {
	return state.Org(ctx)
}

func (state *launchState) Org(ctx context.Context) (*uiex.Organization, error) {
	org, err := cacheGrab(state.cache, "org,"+state.Plan.OrgSlug, func() (*uiex.Organization, error) {
		org, err := uiexutil.ClientFromContext(ctx).GetOrganization(ctx, state.Plan.OrgSlug)
		if err != nil {
			return nil, fmt.Errorf("failed to get org %q for state: %w", state.Plan.OrgSlug, err)
		}

		return org, nil
	})
	if err != nil {
		return nil, err
	}
	// Record the org as soon as it's known, so a launch that fails later
	// (e.g. in CreateApp: name taken, payment method required) still reports it.
	if org.InternalNumericID != 0 {
		state.orgID = strconv.FormatUint(org.InternalNumericID, 10)
	}

	return org, nil
}

// ensureOrgToken gets this command a token for the plan's organization if it
// holds none. The Launch UI lets the user pick an organization they created or
// joined after this command started, which is after it last asked web which
// organizations to hold tokens for, and the app is created with those tokens.
func (state *launchState) ensureOrgToken(ctx context.Context) {
	org, err := state.orgCompact(ctx)
	if err != nil {
		// Whatever needs the organization next reports this.
		return
	}
	if err := config.EnsureOrgToken(ctx, config.Tokens(ctx), org.InternalNumericID); err != nil {
		logger.FromContext(ctx).Debugf("failed to get a token for organization %s: %v", org.Slug, err)
	}
}

func (state *launchState) Region(ctx context.Context) (fly.Region, error) {
	flapsClient := flapsutil.ClientFromContext(ctx)
	regions, err := cacheGrab(state.cache, "regions", func() ([]fly.Region, error) {
		regionData, err := flapsClient.GetRegions(ctx)
		if err != nil {
			return nil, err
		}
		regions := regionData.Regions
		// Filter out deprecated regions
		regions = lo.Filter(regions, func(r fly.Region, _ int) bool {
			return !r.Deprecated
		})

		return regions, nil
	})
	if err != nil {
		return fly.Region{}, err
	}

	region, ok := lo.Find(regions, func(r fly.Region) bool {
		return r.Code == state.Plan.RegionCode
	})
	if !ok {
		return region, fmt.Errorf("region %s not found. Is this a valid region according to `fly platform regions`?", state.Plan.RegionCode)
	}

	return region, nil
}

// PlanSummary returns a human-readable summary of the launch plan.
// Used to confirm the plan before executing it.
func (state *launchState) PlanSummary(ctx context.Context) (string, error) {
	state.appConfig.Compute = state.Plan.Compute

	// Preview the same overrides Launch will write without changing the
	// original plan before the user has a chance to edit it.
	cfg := *state.appConfig
	cfg.Compute = helpers.Clone(cfg.Compute)
	state.applyPlanCompute(&cfg)
	fakeMachine, err := cfg.PreviewMachineConfig(ctx, cfg.DefaultProcessName())
	if err != nil {
		return "", fmt.Errorf("failed to resolve machine guest config: %w", err)
	}
	guestStr := fakeMachine.Guest.String()

	if len(cfg.Compute) > 1 {
		guestStr += fmt.Sprintf(", %d more", len(cfg.Compute)-1)
	}

	org, err := state.orgCompact(ctx)
	if err != nil {
		return "", err
	}

	// A region left to be chosen in the Launch UI can hold a code that failed
	// placement ("any", or a region that doesn't exist); it shows as
	// <unspecified> below, so don't look it up.
	var region fly.Region
	if state.PlanSource.regionSource != recoverableSpecifyInUi {
		region, err = state.Region(ctx)
		if err != nil {
			return "", err
		}
	}

	postgresStr, err := describePostgresPlan(state.Plan)
	if err != nil {
		return "", err
	}

	redisStr, err := describeRedisPlan(ctx, state.Plan.Redis)
	if err != nil {
		return "", err
	}

	tigrisStr, err := describeObjectStoragePlan(state.Plan.ObjectStorage)
	if err != nil {
		return "", err
	}

	rows := [][]string{
		{"Organization", org.Name, state.PlanSource.orgSource},
		{"Name", state.Plan.AppName, state.PlanSource.appNameSource},
		{"Region", region.Name, state.PlanSource.regionSource},
		{"App Machines", guestStr, state.PlanSource.computeSource},
		{"Postgres", postgresStr, state.PlanSource.postgresSource},
		{"Redis", redisStr, state.PlanSource.redisSource},
		{"Tigris", tigrisStr, state.PlanSource.tigrisSource},
	}

	if state.PlanSource.sentrySource != "not requested" {
		rows = append(rows, []string{"Sentry", strconv.FormatBool(state.Plan.Sentry), state.PlanSource.sentrySource})
	}

	for _, row := range rows {
		// TODO: This is a hack. It'd be nice to not require a special sentinel value for the description,
		//       but it works OK for now. I'd special-case on value=="" instead, but that isn't *necessarily*
		//       a failure case for every field.
		if row[2] == recoverableSpecifyInUi {
			row[1] = "<unspecified>"
		}
	}

	colLengths := []int{0, 0, 0}
	for _, row := range rows {
		for i, col := range row {
			if len(col) > colLengths[i] {
				colLengths[i] = len(col)
			}
		}
	}

	io := iostreams.FromContext(ctx)
	colorize := io.ColorScheme()

	var ret strings.Builder
	for _, row := range rows {

		label := row[0]
		value := row[1]
		source := row[2]

		labelSpaces := strings.Repeat(" ", colLengths[0]-len(label))
		valueSpaces := strings.Repeat(" ", colLengths[1]-len(value))

		fmt.Fprintf(&ret, "%s: %s%s %s(%s)\n", label, labelSpaces, colorize.Purple(value), valueSpaces, colorize.Yellow(source))
	}

	return ret.String(), nil
}

func (state *launchState) validateExtensions(ctx context.Context) error {
	// This is written a little awkwardly with the expectation
	// that we'll probably need more validation in the future.
	// When that happens we can just errors.Join(a(), b(), c()...)
	return nil
}

// reportTo copies what the state knows about the app and org into the launch
// metrics, on every exit path. The app name can change after it was first
// recorded, in the web UI or when the derived name is taken; renamed reports
// whether it did.
func (state *launchState) reportTo(status *metrics.LaunchStatusPayload) (renamed bool) {
	if state == nil {
		return false
	}
	status.OrgID = state.orgID
	status.AppID = state.appID
	if state.Plan != nil && state.Plan.AppName != "" && state.Plan.AppName != status.AppName {
		status.AppName = state.Plan.AppName
		return true
	}

	return false
}
