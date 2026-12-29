package launch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command/launch/plan"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/requestauth/authtest"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

// The plan is validated when it's built and again when it's launched.
func TestValidateHighAvailabilityWarnsOnce(t *testing.T) {
	for _, tc := range []struct {
		name      string
		billable  bool
		wantValid bool
		wantCount int
	}{
		{name: "org without a payment method", billable: false, wantValid: false, wantCount: 1},
		{name: "billable org", billable: true, wantValid: true, wantCount: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ios, _, _, errOut := iostreams.Test()
			ctx := iostreams.NewContext(context.Background(), ios)
			cache := &planBuildCache{}
			p := &plan.LaunchPlan{HighAvailability: true}

			assert.Equal(t, tc.wantValid, cache.validateHighAvailability(ctx, p, tc.billable))
			assert.Equal(t, tc.wantValid, cache.validateHighAvailability(ctx, p, tc.billable))
			assert.Equal(t, strings.Repeat(noPaymentMethodHANotice+"\n", tc.wantCount), errOut.String())
		})
	}
}

func newDetermineOrgCtx(t *testing.T, orgFlag string) context.Context {
	t.Helper()

	ctx := context.Background()

	flagSet := pflag.NewFlagSet("test", pflag.ContinueOnError)
	flagSet.String("org", "", "")
	flagSet.Bool("attach", false, "")

	if orgFlag != "" {
		require.NoError(t, flagSet.Set("org", orgFlag))
	}

	return flagctx.NewContext(ctx, flagSet)
}

func TestAppNameTaken(t *testing.T) {
	someErr := errors.New("flaps is having a day")

	for _, tc := range []struct {
		name      string
		available bool
		err       error
		wantTaken bool
		wantErr   error
	}{
		{name: "available", available: true},
		{name: "taken", available: false, wantTaken: true},
		{name: "error propagates", err: someErr, wantErr: someErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked string
			ctx := flapsutil.NewContextWithClient(context.Background(), &mock.FlapsClient{
				AppNameAvailableFunc: func(ctx context.Context, name string) (bool, error) {
					asked = name

					return tc.available, tc.err
				},
			})

			taken, err := appNameTaken(ctx, "some-app")

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantTaken, taken)
			assert.Equal(t, "some-app", asked)
		})
	}
}

func TestDetermineOrg(t *testing.T) {
	personalOrg := uiex.Organization{
		ID:       "org-id-personal",
		Slug:     "personal",
		RawSlug:  "lubien-org-339",
		Name:     "Lubien Org",
		Personal: true,
	}
	teamOrg := uiex.Organization{
		ID:      "org-id-team",
		Slug:    "my-team",
		RawSlug: "my-team",
		Name:    "My Team",
	}
	orgs := []uiex.Organization{personalOrg, teamOrg}

	makeClient := func() *mock.UiexClient {
		return &mock.UiexClient{
			ListOrganizationsFunc: func(ctx context.Context, admin bool) ([]uiex.Organization, error) {
				return orgs, nil
			},
		}
	}

	t.Run("no org flag defaults to personal", func(t *testing.T) {
		ctx := newDetermineOrgCtx(t, "")
		ctx = uiexutil.NewContextWithClient(ctx, makeClient())

		org, _, err := determineOrg(ctx, nil)
		require.NoError(t, err)
		assert.Equal(t, "personal", org.Slug)
		assert.Equal(t, "lubien-org-339", org.RawSlug)
	})

	t.Run("canonical personal slug", func(t *testing.T) {
		ctx := newDetermineOrgCtx(t, "personal")
		ctx = uiexutil.NewContextWithClient(ctx, makeClient())

		org, _, err := determineOrg(ctx, nil)
		require.NoError(t, err)
		assert.Equal(t, "personal", org.Slug)
		assert.Equal(t, "lubien-org-339", org.RawSlug)
	})

	t.Run("real raw slug of personal org", func(t *testing.T) {
		ctx := newDetermineOrgCtx(t, "lubien-org-339")
		ctx = uiexutil.NewContextWithClient(ctx, makeClient())

		org, _, err := determineOrg(ctx, nil)
		require.NoError(t, err)
		assert.Equal(t, "personal", org.Slug)
		assert.Equal(t, "lubien-org-339", org.RawSlug)
	})

	t.Run("team org by slug", func(t *testing.T) {
		ctx := newDetermineOrgCtx(t, "my-team")
		ctx = uiexutil.NewContextWithClient(ctx, makeClient())

		org, _, err := determineOrg(ctx, nil)
		require.NoError(t, err)
		assert.Equal(t, "my-team", org.Slug)
	})

	t.Run("org by display name", func(t *testing.T) {
		ctx := newDetermineOrgCtx(t, "My Team")
		ctx = uiexutil.NewContextWithClient(ctx, makeClient())

		org, _, err := determineOrg(ctx, nil)
		require.NoError(t, err)
		assert.Equal(t, "my-team", org.Slug)
	})

	t.Run("unknown org returns error and falls back to personal", func(t *testing.T) {
		ctx := newDetermineOrgCtx(t, "does-not-exist")
		ctx = uiexutil.NewContextWithClient(ctx, makeClient())

		org, _, err := determineOrg(ctx, nil)
		assert.Error(t, err)
		require.NotNil(t, org)
		assert.Equal(t, "personal", org.Slug)
	})
}

// newBuildManifestCtx is a non-interactive context carrying every launch flag,
// with --image set so no source scanning happens.
func newBuildManifestCtx(t *testing.T) context.Context {
	t.Helper()

	ios, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), ios)

	flags := New().Flags()
	require.NoError(t, flags.Set("image", "nginx:alpine"))
	require.NoError(t, flags.Set("path", t.TempDir()))

	return flagctx.NewContext(ctx, flags)
}

// An organization with no payment method has a machine limit of zero, so the
// placements request that picks the region fails with "requested machine
// count exceeds organization limit", which never mentions billing. The billing
// check has to run before it.
func TestBuildManifestChecksBillingBeforePlacement(t *testing.T) {
	errOrgLimit := errors.New("requested machine count exceeds organization limit")

	for _, tc := range []struct {
		name       string
		status     uiex.BillingStatus
		planStep   string
		wantPlaced bool
	}{
		{name: "no payment method", status: uiex.BillingStatusSourceRequired},
		{name: "trial ended", status: uiex.BillingStatusTrialEnded},
		{name: "trial active", status: uiex.BillingStatusTrialActive, wantPlaced: true},
		{name: "current", status: uiex.BillingStatusCurrent, wantPlaced: true},
		{name: "past due", status: uiex.BillingStatusPastDue, wantPlaced: true},
		{name: "unknown status", status: "SOMETHING_NEW", wantPlaced: true},
		// The deployer drives launch through plan steps; it never had this check.
		{name: "plan step", status: uiex.BillingStatusSourceRequired, planStep: "propose", wantPlaced: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := newBuildManifestCtx(t)
			if tc.planStep != "" {
				ctx = context.WithValue(ctx, plan.PlanStepKey, tc.planStep)
			}
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
				ListOrganizationsFunc: func(context.Context, bool) ([]uiex.Organization, error) {
					return []uiex.Organization{{Slug: "personal", RawSlug: "someone-123", Personal: true, BillingStatus: tc.status}}, nil
				},
			})

			placed := false
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				GetAppFunc: func(context.Context, string) (*flaps.App, error) {
					return nil, errors.New("app not found")
				},
				AppNameAvailableFunc: func(context.Context, string) (bool, error) { return true, nil },
				// Stop the build right here either way; only the ordering matters.
				GetPlacementsFunc: func(context.Context, *flaps.GetPlacementsRequest) ([]flaps.RegionPlacement, error) {
					placed = true

					return nil, errOrgLimit
				},
			})

			_, _, err := buildManifest(ctx, nil, &recoverableErrorBuilder{canEnterUi: false})
			require.Error(t, err)
			assert.Equal(t, tc.wantPlaced, placed, "placements requested")

			if !tc.wantPlaced {
				assert.Contains(t, err.Error(), "payment method")
				assert.Contains(t, flyerr.GetErrorSuggestion(err), "https://fly.io/dashboard/personal/billing")
			}
		})
	}
}

// A manifest given with --from-manifest skips buildManifest, so its billing
// check has to happen when the launch state is built from the manifest. A
// manifest buildManifest just produced was checked already, and plan steps (the
// deployer) skip the check.
func TestStateFromManifestChecksBilling(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cache    planBuildCache
		planStep string
		wantErr  bool
	}{
		{name: "manifest loaded from a file", cache: planBuildCache{appNameValidated: true}, wantErr: true},
		{name: "manifest from buildManifest", cache: planBuildCache{appNameValidated: true, billingChecked: true}},
		{name: "plan step", cache: planBuildCache{appNameValidated: true}, planStep: "create"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := newBuildManifestCtx(t)
			require.NoError(t, flag.FromContext(ctx).Set("no-deploy", "true")) // no remote builder warm-up
			if tc.planStep != "" {
				ctx = context.WithValue(ctx, plan.PlanStepKey, tc.planStep)
			}
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
				GetOrganizationFunc: func(context.Context, string) (*uiex.Organization, error) {
					return &uiex.Organization{Slug: "personal", BillingStatus: uiex.BillingStatusSourceRequired}, nil
				},
			})

			m := LaunchManifest{
				Plan:       &plan.LaunchPlan{AppName: "my-app", OrgSlug: "personal"},
				PlanSource: newDefaultPlanSource("from manifest"),
				Config:     appconfig.NewConfig(),
			}
			tc.cache.appConfig = m.Config

			_, err := stateFromManifest(ctx, m, &tc.cache, &recoverableErrorBuilder{canEnterUi: false})

			if !tc.wantErr {
				require.NoError(t, err)

				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "payment method")
			assert.Contains(t, flyerr.GetErrorSuggestion(err), "https://fly.io/dashboard/personal/billing")
		})
	}
}

// newDetermineBaseAppConfigCtx builds a context wired with the flags that
// determineBaseAppConfig reads. Pass configPath="" to leave --config unset.
func newDetermineBaseAppConfigCtx(t *testing.T, copyConfigFlag, explicitConfigPath bool) context.Context {
	t.Helper()

	ctx := context.Background()
	ctx = iostreams.NewContext(ctx, iostreams.System())

	flagSet := pflag.NewFlagSet("test", pflag.ContinueOnError)
	flagSet.String("config", "", "")
	flagSet.Bool("copy-config", false, "")
	flagSet.Bool("attach", false, "")
	flagSet.Bool("yes", false, "")

	if copyConfigFlag {
		require.NoError(t, flagSet.Set("copy-config", "true"))
	}
	if explicitConfigPath {
		require.NoError(t, flagSet.Set("config", "fly.custom.toml"))
	}

	return flagctx.NewContext(ctx, flagSet)
}

func TestDetermineBaseAppConfig(t *testing.T) {
	// existingCfg simulates what LoadAppConfigIfPresent puts in context when
	// the customer has a custom fly.toml with a non-default dockerfile.
	existingCfg := appconfig.NewConfig()
	existingCfg.Build = &appconfig.Build{
		Dockerfile: "docker.ui-server.dockerfile",
	}

	t.Run("no flags and no existing config returns blank config", func(t *testing.T) {
		ctx := newDetermineBaseAppConfigCtx(t, false, false)
		// No config in context — simulates no fly.toml present.

		cfg, copied, err := determineBaseAppConfig(ctx)
		require.NoError(t, err)
		assert.False(t, copied)
		assert.Nil(t, cfg.Build)
	})

	t.Run("--copy-config adopts existing config without prompting", func(t *testing.T) {
		ctx := newDetermineBaseAppConfigCtx(t, true, false)
		ctx = appconfig.WithConfig(ctx, existingCfg)

		cfg, copied, err := determineBaseAppConfig(ctx)
		require.NoError(t, err)
		assert.True(t, copied)
		assert.Equal(t, "docker.ui-server.dockerfile", cfg.Build.Dockerfile)
	})

	t.Run("explicit --config adopts existing config without prompting", func(t *testing.T) {
		// This is the deployer scenario: --config fly.custom.toml is passed but
		// --copy-config is not. The explicit path signals intent, so we must
		// not fall through to source scanning with an empty config.
		ctx := newDetermineBaseAppConfigCtx(t, false, true)
		ctx = appconfig.WithConfig(ctx, existingCfg)

		cfg, copied, err := determineBaseAppConfig(ctx)
		require.NoError(t, err)
		assert.True(t, copied)
		assert.Equal(t, "docker.ui-server.dockerfile", cfg.Build.Dockerfile)
	})

	t.Run("no flags in non-interactive mode returns error naming the flags", func(t *testing.T) {
		ctx := newDetermineBaseAppConfigCtx(t, false, false)
		ctx = appconfig.WithConfig(ctx, existingCfg)
		// Non-interactive iostreams → prompt.Confirm returns ErrNonInteractive.
		ios, _, _, _ := iostreams.Test()
		ctx = iostreams.NewContext(ctx, ios)

		_, _, err := determineBaseAppConfig(ctx)
		require.ErrorIs(t, err, prompt.ErrNonInteractive)
		assert.Contains(t, err.Error(), "--copy-config")
		assert.Contains(t, err.Error(), "fly deploy")
	})

	// --yes skips the question but can't answer it: replacing fly.toml
	// launched a second app named after the directory.
	t.Run("--yes returns error naming the flags instead of replacing", func(t *testing.T) {
		ctx := newDetermineBaseAppConfigCtx(t, false, false)
		ctx = appconfig.WithConfig(ctx, existingCfg)
		require.NoError(t, flagctx.FromContext(ctx).Parse([]string{"--yes"}))

		cfg, copied, err := determineBaseAppConfig(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--copy-config")
		assert.Contains(t, err.Error(), "fly deploy")
		assert.Nil(t, cfg)
		assert.False(t, copied)
	})

	t.Run("--yes --copy-config adopts existing config", func(t *testing.T) {
		ctx := newDetermineBaseAppConfigCtx(t, false, false)
		ctx = appconfig.WithConfig(ctx, existingCfg)
		require.NoError(t, flagctx.FromContext(ctx).Parse([]string{"--yes", "--copy-config"}))

		cfg, copied, err := determineBaseAppConfig(ctx)
		require.NoError(t, err)
		assert.True(t, copied)
		assert.Equal(t, "docker.ui-server.dockerfile", cfg.Build.Dockerfile)
	})

	t.Run("--yes --copy-config=false returns blank config", func(t *testing.T) {
		ctx := newDetermineBaseAppConfigCtx(t, false, false)
		ctx = appconfig.WithConfig(ctx, existingCfg)
		require.NoError(t, flagctx.FromContext(ctx).Parse([]string{"--yes", "--copy-config=false"}))

		cfg, copied, err := determineBaseAppConfig(ctx)
		require.NoError(t, err)
		assert.False(t, copied)
		assert.Nil(t, cfg.Build)
	})

	t.Run("plan steps with --yes keep returning blank config", func(t *testing.T) {
		// generate is the plan step (the deployer) that loads fly.toml and
		// takes --yes.
		ctx := newDetermineBaseAppConfigCtx(t, false, false)
		ctx = appconfig.WithConfig(ctx, existingCfg)
		ctx = context.WithValue(ctx, plan.PlanStepKey, "generate")
		require.NoError(t, flagctx.FromContext(ctx).Parse([]string{"--yes"}))

		cfg, copied, err := determineBaseAppConfig(ctx)
		require.NoError(t, err)
		assert.False(t, copied)
		assert.Nil(t, cfg.Build)
	})
}

// newNudgeCtx is a non-interactive context carrying every launch flag, where
// the user can see an app named "existing-app".
func newNudgeCtx(t *testing.T, args ...string) context.Context {
	t.Helper()

	ios, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), ios)

	flags := New().Flags()
	require.NoError(t, flags.Parse(args))
	ctx = flagctx.NewContext(ctx, flags)

	return flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		GetAppFunc: func(_ context.Context, name string) (*flaps.App, error) {
			if name == "existing-app" {
				return &flaps.App{Name: name}, nil
			}

			return nil, errors.New("app not found")
		},
	})
}

// Launching under the name of an app the user already has usually means they
// wanted `fly deploy`. Interactively they are asked; headless there is nobody
// to ask, and a new app under a generated name is the one outcome nobody chose.
func TestNudgeTowardsDeployNonInteractive(t *testing.T) {
	t.Run("existing app fails with directions", func(t *testing.T) {
		taken, _, err := nudgeTowardsDeploy(newNudgeCtx(t), "existing-app")

		require.ErrorIs(t, err, prompt.ErrNonInteractive)
		assert.True(t, taken)
		assert.Contains(t, err.Error(), "fly deploy")
		assert.Contains(t, err.Error(), "--generate-name")
	})

	t.Run("unknown app proceeds", func(t *testing.T) {
		taken, _, err := nudgeTowardsDeploy(newNudgeCtx(t), "new-app")

		require.NoError(t, err)
		assert.False(t, taken)
	})

	t.Run("--yes launches a new app", func(t *testing.T) {
		taken, _, err := nudgeTowardsDeploy(newNudgeCtx(t, "--yes"), "existing-app")

		require.NoError(t, err)
		assert.False(t, taken)
	})

	t.Run("plan steps keep generating a name", func(t *testing.T) {
		// The deployer drives launch through plan steps, headless.
		ctx := context.WithValue(newNudgeCtx(t), plan.PlanStepKey, "propose")

		taken, _, err := nudgeTowardsDeploy(ctx, "existing-app")

		require.NoError(t, err)
		assert.True(t, taken)
	})
}

func TestLaunchNameCheckWait(t *testing.T) {
	for _, tc := range []struct {
		args  []string
		query string
	}{
		{nil, "wait=false"},
		{[]string{"--yes"}, "wait=false"},
		{[]string{"--generate-name"}, "wait=false"},
		{[]string{"--manifest"}, ""},
		{[]string{"--no-create-app"}, ""},
		{[]string{"--no-create"}, ""},
		{[]string{"--name", "chosen"}, ""},
		{[]string{"--yes", "--name", "chosen"}, ""},
	} {
		t.Run("launch "+strings.Join(tc.args, " "), func(t *testing.T) {
			var queries []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				queries = append(queries, r.URL.RawQuery)
				http.Error(w, "app not found", http.StatusNotFound)
			}))
			defer func() {
				server.Close()
				assert.Equal(t, []string{tc.query}, queries)
			}()
			t.Setenv("FLY_FLAPS_BASE_URL", server.URL)
			dir := t.TempDir()
			writeFiles(t, dir, goApp)
			t.Chdir(dir)
			ctx, _, _ := newManifestEnv().launchContext(t, dir, append(tc.args, "--no-deploy")...)
			client, err := flaps.NewWithOptions(ctx, flaps.NewClientOpts{})
			require.NoError(t, err)
			fc := flapsutil.ClientFromContext(ctx).(*mock.FlapsClient)
			fc.GetAppFunc = client.GetApp
			fc.AppNameAvailableFunc = client.AppNameAvailable
			m, cache, err := buildManifest(ctx, nil, &recoverableErrorBuilder{})
			require.NoError(t, err)
			state, err := stateFromManifest(ctx, *m, cache, &recoverableErrorBuilder{})
			require.NoError(t, err)
			assert.Equal(t, tc.args == nil, state.tentativeAppName)
		})
	}
}

// A 404 from the deploy nudge already answers the availability check.
func TestDetermineAppNameChecksNameOnce(t *testing.T) {
	notFound := &flaps.FlapsError{ResponseStatusCode: http.StatusNotFound}
	forbidden := &flaps.FlapsError{ResponseStatusCode: http.StatusForbidden}

	for _, tc := range []struct {
		name          string
		args          []string
		getAppErr     error
		available     bool
		wantName      string
		wantGetApp    int
		wantAvailable int
	}{
		{name: "not found skips the availability check", getAppErr: notFound, wantName: "some-app", wantGetApp: 1},
		{name: "wrapped not found skips the availability check", getAppErr: fmt.Errorf("get app: %w", notFound), wantName: "some-app", wantGetApp: 1},
		{name: "not found sentinel skips the availability check", getAppErr: flaps.ErrFlapsNotFound, wantName: "some-app", wantGetApp: 1},
		{name: "other errors still check availability", getAppErr: errors.New("flaps is having a day"), available: true, wantName: "some-app", wantGetApp: 1, wantAvailable: 1},
		{name: "not found text still checks availability", getAppErr: errors.New("app not found (404)"), available: true, wantName: "some-app", wantGetApp: 1, wantAvailable: 1},
		{name: "forbidden still checks availability", getAppErr: forbidden, wantGetApp: 1, wantAvailable: 2},
		{name: "wrapped forbidden still checks availability", getAppErr: fmt.Errorf("get app: %w", forbidden), wantGetApp: 1, wantAvailable: 2},
		{name: "--yes still checks availability", args: []string{"--yes"}, available: true, wantName: "some-app", wantAvailable: 1},
		{name: "--no-create-app still checks availability", args: []string{"--no-create-app"}, available: true, wantName: "some-app", wantAvailable: 1},
		{name: "--no-create alias still checks availability", args: []string{"--no-create"}, available: true, wantName: "some-app", wantAvailable: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ios, _, _, _ := iostreams.Test()
			ctx := iostreams.NewContext(context.Background(), ios)

			flags := New().Flags()
			require.NoError(t, flags.Parse(append([]string{"--name", "some-app"}, tc.args...)))
			ctx = flagctx.NewContext(ctx, flags)

			var getApp, available int
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				GetAppFunc: func(context.Context, string) (*flaps.App, error) {
					getApp++

					return nil, tc.getAppErr
				},
				AppNameAvailableFunc: func(_ context.Context, name string) (bool, error) {
					available++

					// Generated fallback names are always free.
					return tc.available || name != "some-app", nil
				},
			})

			appName, _, err := determineAppName(ctx, nil, &appconfig.Config{}, "fly.toml", false)

			require.NoError(t, err)
			if tc.wantName != "" {
				assert.Equal(t, tc.wantName, appName)
			} else {
				assert.NotEqual(t, "some-app", appName)
			}
			assert.Equal(t, tc.wantGetApp, getApp, "GetApp calls")
			assert.Equal(t, tc.wantAvailable, available, "AppNameAvailable calls")
		})
	}
}

// Mumbai (bom) is deprecated: the regions list filters it out and placements
// rejects it, so a fly.toml that still names it has to be moved like the other
// retired regions. The summary and any error say so.
func TestDetermineRegionReplacesDeprecatedRegion(t *testing.T) {
	const retiredWarning = "Warning: region bom is retired, using sin instead\n"

	for _, tc := range []struct {
		name            string
		flagRegion      string
		primaryRegion   string
		placements      []flaps.RegionPlacement
		placementsErr   error
		wantAsked       string
		wantRegion      string
		wantExplanation string
		wantErr         string
		wantWarning     string
	}{
		{
			name:            "from fly.toml",
			primaryRegion:   "bom",
			placements:      []flaps.RegionPlacement{{Region: "sin", Count: 1}},
			wantAsked:       "sin",
			wantRegion:      "sin",
			wantExplanation: "from your fly.toml; bom is retired",
			wantWarning:     retiredWarning,
		},
		{
			name:            "from the command line",
			flagRegion:      " BoM ",
			placements:      []flaps.RegionPlacement{{Region: "sin", Count: 1}},
			wantAsked:       "sin",
			wantRegion:      "sin",
			wantExplanation: "specified on the command line; bom is retired",
			wantWarning:     retiredWarning,
		},
		{
			name:          "replacement rejected keeps the replacement for the UI",
			primaryRegion: "bom",
			placementsErr: errors.New("invalid region"),
			wantAsked:     "sin",
			wantRegion:    "sin",
			wantErr:       "failed to determine region: region bom from your fly.toml (retired, using sin): invalid region",
			wantWarning:   retiredWarning,
		},
		{
			name:          "replacement has no capacity",
			primaryRegion: "bom",
			wantAsked:     "sin",
			wantRegion:    "sin",
			wantErr:       "region bom from your fly.toml (retired, using sin): no regions with capacity for the requested configuration",
			wantWarning:   retiredWarning,
		},
		{
			name:          "invalid region",
			flagRegion:    "maa",
			placementsErr: errors.New("invalid region"),
			wantAsked:     "maa",
			wantRegion:    "maa",
			wantErr:       "failed to determine region: region maa specified on the command line: invalid region",
		},
		{
			name:          "no capacity",
			primaryRegion: "maa",
			wantAsked:     "maa",
			wantRegion:    "maa",
			wantErr:       "region maa from your fly.toml: no regions with capacity for the requested configuration",
		},
		{
			name:          "no region given, placements fails",
			placementsErr: errors.New("invalid region"),
			wantAsked:     "any",
			wantRegion:    "any",
			wantErr:       "failed to determine region: invalid region",
		},
		{
			name:       "no region given, no capacity",
			wantAsked:  "any",
			wantRegion: "any",
			wantErr:    "no regions with capacity for the requested configuration",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := newBuildManifestCtx(t)
			if tc.flagRegion != "" {
				require.NoError(t, flag.FromContext(ctx).Set("region", tc.flagRegion))
			}

			var asked string
			flapsClient := &mock.FlapsClient{
				GetPlacementsFunc: func(ctx context.Context, req *flaps.GetPlacementsRequest) ([]flaps.RegionPlacement, error) {
					authtest.Organization(t, 7)(ctx)
					require.Equal(t, "personal", req.Org)
					asked = req.Region

					return tc.placements, tc.placementsErr
				},
			}

			config := appconfig.NewConfig()
			config.PrimaryRegion = tc.primaryRegion

			ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
			region, explanation, err := determineRegion(ctx, config, &uiex.Organization{Slug: "personal", InternalNumericID: 7}, &fly.MachineGuest{}, true)

			assert.Equal(t, tc.wantAsked, asked)
			assert.Equal(t, tc.wantRegion, region)
			assert.Equal(t, tc.wantWarning, stderrOf(ctx))

			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Equal(t, tc.wantErr, err.Error())
				assert.Equal(t, recoverableSpecifyInUi, explanation)

				var recoverable recoverableInUiError
				assert.ErrorAs(t, err, &recoverable)

				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantExplanation, explanation)
		})
	}
}

func stderrOf(ctx context.Context) string {
	return iostreams.FromContext(ctx).ErrOut.(*bytes.Buffer).String()
}

// Replacement isn't applied twice, so a retired region must never point at
// another retired region.
func TestDeprecatedRegionReplacementsAreLive(t *testing.T) {
	for retired, replacement := range deprecatedRegionReplacements {
		assert.NotContains(t, deprecatedRegionReplacements, replacement, "%s moves to a retired region", retired)
	}
}

// A manifest skips buildManifest, so without this a retired region gets to
// state.Region and fails with "region bom not found".
func TestNormalizeLoadedManifest(t *testing.T) {
	const warning = "Warning: region bom is retired, using sin instead\n"

	t.Run("generate overrides the manifest app and its source", func(t *testing.T) {
		flags := newGenerate().Flags()
		require.NoError(t, flags.Parse([]string{"plan.json", "--app", "requested", "--org", "owner", "--region", "ord"}))
		ctx := flagctx.NewContext(context.WithValue(t.Context(), plan.PlanStepKey, "generate"), flags)
		m := LaunchManifest{Plan: &plan.LaunchPlan{AppName: "original"}}

		normalizeLoadedManifest(ctx, &m)

		require.Equal(t, "requested", m.Plan.AppName)
		require.Equal(t, "--app", m.PlanSource.appNameSource)
		require.Equal(t, "owner", m.Plan.OrgSlug)
		require.Equal(t, "ord", m.Plan.RegionCode)
	})

	t.Run("moves a retired region", func(t *testing.T) {
		ctx := newBuildManifestCtx(t)
		ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
			GetRegionsFunc: func(context.Context) (*flaps.RegionData, error) {
				return &flaps.RegionData{Regions: []fly.Region{
					{Code: "bom", Name: "Mumbai", Deprecated: true},
					{Code: "sin", Name: "Singapore"},
				}}, nil
			},
		})
		m := LaunchManifest{
			Plan:       &plan.LaunchPlan{RegionCode: "bom"},
			PlanSource: newDefaultPlanSource("from manifest"),
		}

		normalizeLoadedManifest(ctx, &m)

		assert.Equal(t, "sin", m.Plan.RegionCode)
		assert.Equal(t, "from manifest; bom is retired", m.PlanSource.regionSource)
		assert.Equal(t, warning, stderrOf(ctx))

		state := &launchState{LaunchManifest: m, cache: map[string]any{}}
		region, err := state.Region(ctx)
		require.NoError(t, err)
		assert.Equal(t, "Singapore", region.Name)
	})

	t.Run("moves the databases with the app", func(t *testing.T) {
		m := LaunchManifest{Plan: &plan.LaunchPlan{
			RegionCode: "bom",
			Postgres:   plan.PostgresPlan{ManagedPostgres: &plan.ManagedPostgresPlan{Region: "bom"}},
		}}

		normalizeLoadedManifest(newBuildManifestCtx(t), &m)

		assert.Equal(t, "sin", m.Plan.Postgres.ManagedPostgres.Region)
	})

	// redis.Create rejects a replica in the primary region.
	for _, tc := range []struct {
		name     string
		primary  string
		replicas []string
		want     []string
	}{
		{name: "replica moves", primary: "iad", replicas: []string{"bom", "ams"}, want: []string{"sin", "ams"}},
		{name: "replica moves with the primary", primary: "bom", replicas: []string{"iad", "bom"}, want: []string{"iad"}},
		{name: "primary moves onto a replica", primary: "bom", replicas: []string{"sin", "iad"}, want: []string{"iad"}},
		{name: "replicas collapse", primary: "iad", replicas: []string{"hkg", "bom"}, want: []string{"sin"}},
		{name: "nothing retired is left alone", primary: "iad", replicas: []string{"iad", "ams", "ams"}, want: []string{"iad", "ams", "ams"}},
	} {
		t.Run("redis: "+tc.name, func(t *testing.T) {
			m := LaunchManifest{Plan: &plan.LaunchPlan{
				RegionCode: tc.primary,
				Redis:      plan.RedisPlan{UpstashRedis: &plan.UpstashRedisPlan{ReadReplicas: tc.replicas}},
			}}

			normalizeLoadedManifest(newBuildManifestCtx(t), &m)

			assert.Equal(t, tc.want, m.Plan.Redis.UpstashRedis.ReadReplicas)
		})
	}

	t.Run("leaves live regions", func(t *testing.T) {
		ctx := newBuildManifestCtx(t)
		m := LaunchManifest{
			Plan: &plan.LaunchPlan{
				RegionCode: "iad",
				Postgres:   plan.PostgresPlan{ManagedPostgres: &plan.ManagedPostgresPlan{Region: "iad"}},
				Redis:      plan.RedisPlan{UpstashRedis: &plan.UpstashRedisPlan{ReadReplicas: []string{"iad"}}},
			},
			PlanSource: newDefaultPlanSource("from manifest"),
		}

		normalizeLoadedManifest(ctx, &m)

		assert.Equal(t, "iad", m.Plan.RegionCode)
		assert.Equal(t, "iad", m.Plan.Postgres.ManagedPostgres.Region)
		assert.Equal(t, []string{"iad"}, m.Plan.Redis.UpstashRedis.ReadReplicas)
		assert.Equal(t, "from manifest", m.PlanSource.regionSource)
		assert.Empty(t, stderrOf(ctx))
	})

	// PlanSummary reads plan_source, which a hand-written manifest may not have.
	t.Run("no plan source", func(t *testing.T) {
		m := LaunchManifest{Plan: &plan.LaunchPlan{RegionCode: "bom"}}

		normalizeLoadedManifest(newBuildManifestCtx(t), &m)

		require.NotNil(t, m.PlanSource)
		assert.Equal(t, "sin", m.Plan.RegionCode)
		assert.Equal(t, "from manifest; bom is retired", m.PlanSource.regionSource)
		assert.Equal(t, "from manifest", m.PlanSource.orgSource)
	})

	t.Run("no plan", func(t *testing.T) {
		m := LaunchManifest{}

		normalizeLoadedManifest(newBuildManifestCtx(t), &m)

		assert.NotNil(t, m.PlanSource)
	})
}

// The summary row must describe the region the app actually lands in, not the
// one it had before Managed Postgres moved it.
func TestFollowManagedPostgresRegion(t *testing.T) {
	const fromToml = "from your fly.toml; bom is retired"

	for _, tc := range []struct {
		name       string
		pgRegion   string
		source     string
		wantRegion string
		wantSource string
	}{
		{name: "no managed postgres", source: fromToml, wantRegion: "sin", wantSource: fromToml},
		{name: "same region", pgRegion: "sin", source: fromToml, wantRegion: "sin", wantSource: fromToml},
		{name: "moved", pgRegion: "iad", source: fromToml, wantRegion: "iad", wantSource: "chosen for Managed Postgres"},
		{name: "region still left for the UI", pgRegion: "iad", source: recoverableSpecifyInUi, wantRegion: "iad", wantSource: recoverableSpecifyInUi},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lp := &plan.LaunchPlan{RegionCode: "sin"}
			if tc.pgRegion != "" {
				lp.Postgres.ManagedPostgres = &plan.ManagedPostgresPlan{Region: tc.pgRegion}
			}
			source := &launchPlanSource{regionSource: tc.source}

			followManagedPostgresRegion(lp, source, "sin")

			assert.Equal(t, tc.wantRegion, lp.RegionCode)
			assert.Equal(t, tc.wantSource, source.regionSource)
		})
	}
}

// --yes and plan steps never offer the Launch UI, so their recoverable errors
// have to be returned, not deferred to a UI that won't open.
func TestLaunchUiAvailable(t *testing.T) {
	for _, tc := range []struct {
		name        string
		interactive bool
		ci          bool
		flags       []string
		planStep    string
		want        bool
	}{
		{name: "terminal", interactive: true, want: true},
		{name: "not a terminal"},
		{name: "ci", interactive: true, ci: true},
		{name: "--yes", interactive: true, flags: []string{"yes"}},
		{name: "--manifest", interactive: true, flags: []string{"manifest"}},
		{name: "plan step", interactive: true, planStep: "propose"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, name := range []string{"CI", "GITHUB_ACTIONS", "CONTINUOUS_INTEGRATION", "BUILD_NUMBER", "RUN_ID"} {
				t.Setenv(name, "")
				require.NoError(t, os.Unsetenv(name))
			}
			if tc.ci {
				t.Setenv("CI", "true")
			}

			ctx := newBuildManifestCtx(t)
			ios := iostreams.FromContext(ctx)
			ios.SetStdinTTY(tc.interactive)
			ios.SetStdoutTTY(tc.interactive)
			for _, name := range tc.flags {
				require.NoError(t, flag.FromContext(ctx).Set(name, "true"))
			}

			if tc.planStep != "" {
				ctx = context.WithValue(ctx, plan.PlanStepKey, tc.planStep)
			}

			assert.Equal(t, tc.want, launchUiAvailable(ctx))
		})
	}
}

// When placements rejects the region, a terminal launch leaves it to be picked
// in the Launch UI. The summary has to show it as unspecified and list the
// placements error, not fail on the rejected code with "region maa not found".
// A region that resolved is looked up and shown as usual.
func TestPlanSummaryRegion(t *testing.T) {
	for _, tc := range []struct {
		name          string
		flagRegion    string
		placements    []flaps.RegionPlacement
		placementsErr error
		wantSummary   string
		wantError     string
	}{
		{
			name:          "left for the UI",
			flagRegion:    "maa",
			placementsErr: errors.New("invalid region"),
			wantSummary:   `Region:\s+<unspecified>`,
			wantError:     "failed to determine region: region maa specified on the command line: invalid region",
		},
		{
			name:        "resolved",
			flagRegion:  "sin",
			placements:  []flaps.RegionPlacement{{Region: "sin", Count: 1}},
			wantSummary: `Region:\s+Singapore\s+\(specified on the command line\)`,
		},
		{
			name:        "retired",
			flagRegion:  "bom",
			placements:  []flaps.RegionPlacement{{Region: "sin", Count: 1}},
			wantSummary: `Region:\s+Singapore\s+\(specified on the command line; bom is retired\)`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := newBuildManifestCtx(t)
			require.NoError(t, flag.FromContext(ctx).Set("region", tc.flagRegion))
			require.NoError(t, flag.FromContext(ctx).Set("no-deploy", "true"))
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
				ListOrganizationsFunc: func(context.Context, bool) ([]uiex.Organization, error) {
					return []uiex.Organization{{Slug: "personal", Name: "Personal", Personal: true, BillingStatus: uiex.BillingStatusCurrent}}, nil
				},
				GetOrganizationFunc: func(context.Context, string) (*uiex.Organization, error) {
					return &uiex.Organization{Slug: "personal", Name: "Personal", BillingStatus: uiex.BillingStatusCurrent}, nil
				},
			})
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				GetAppFunc: func(context.Context, string) (*flaps.App, error) {
					return nil, errors.New("app not found")
				},
				AppNameAvailableFunc: func(context.Context, string) (bool, error) { return true, nil },
				GetPlacementsFunc: func(context.Context, *flaps.GetPlacementsRequest) ([]flaps.RegionPlacement, error) {
					return tc.placements, tc.placementsErr
				},
				GetRegionsFunc: func(context.Context) (*flaps.RegionData, error) {
					return &flaps.RegionData{Regions: []fly.Region{{Code: "sin", Name: "Singapore"}}}, nil
				},
			})

			recoverable := &recoverableErrorBuilder{canEnterUi: true}
			m, cache, err := buildManifest(ctx, nil, recoverable)
			require.NoError(t, err)

			state, err := stateFromManifest(ctx, *m, cache, recoverable)
			require.NoError(t, err)

			summary, err := state.PlanSummary(ctx)
			require.NoError(t, err)
			assert.Regexp(t, tc.wantSummary, summary)
			if tc.wantError == "" {
				assert.Empty(t, recoverable.build())
			} else {
				assert.Contains(t, recoverable.build(), tc.wantError)
			}
		})
	}
}

// A launch that stops with problems only the Launch UI can fix, by declining
// it or Ctrl-C at the prompt, records them in launch metrics on one line.
func TestRecoverableErrorsSummary(t *testing.T) {
	r := &recoverableErrorBuilder{canEnterUi: true}
	require.NoError(t, r.tryRecover(recoverableInUiError{"region", errors.New("failed to determine region:\n  invalid region")}))
	require.NoError(t, r.tryRecover(recoverableInUiError{"app_name", appNameTakenErr("app")}))

	assert.Equal(t, "failed to determine region: invalid region; app name app is already taken", r.summary())
	assert.Empty(t, (*recoverableErrorBuilder)(nil).summary())
	assert.Empty(t, (&recoverableErrorBuilder{}).summary())

	long := &recoverableErrorBuilder{canEnterUi: true}
	require.NoError(t, long.tryRecover(recoverableInUiError{"region", errors.New(strings.Repeat("€", maxSummaryLen))}))
	s := long.summary()
	assert.True(t, utf8.ValidString(s))
	assert.LessOrEqual(t, len(s), maxSummaryLen+len("…"))
}

func TestResolveManifestRegion(t *testing.T) {
	regionData := &flaps.RegionData{
		Nearest: "ord",
		Regions: []fly.Region{
			{Code: "ord", Latitude: 41.9, Longitude: -87.6},
			{Code: "sin", Latitude: 1.3, Longitude: 103.8},
			{Code: "fra", Latitude: 50.1, Longitude: 8.7},
			{Code: "bom", Latitude: 19.1, Longitude: 72.9, Deprecated: true},
			{Code: "xyz", Latitude: 49.0, Longitude: 2.5, Deprecated: true},
		},
	}
	ctx := flapsutil.NewContextWithClient(context.Background(), &mock.FlapsClient{
		GetRegionsFunc: func(context.Context) (*flaps.RegionData, error) { return regionData, nil },
	})

	for _, tc := range []struct{ in, want string }{
		{"any", "ord"},
		{"", "ord"},
		{" ANY ", "ord"},
		{"fra", "fra"},
		{"qro", "iad"}, // retired, with a known replacement
		{"bom", "sin"}, // retired, with a known replacement
		{"xyz", "fra"},
	} {
		t.Run(tc.in, func(t *testing.T) {
			p := &plan.LaunchPlan{RegionCode: tc.in}
			require.NoError(t, resolveManifestRegion(ctx, p))
			assert.Equal(t, tc.want, p.RegionCode)
		})
	}

	t.Run("unknown region", func(t *testing.T) {
		p := &plan.LaunchPlan{RegionCode: "nope"}
		err := resolveManifestRegion(ctx, p)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "fly platform regions")
	})
}

const deprecatedCDG = "Region cdg is deprecated and cannot have new resources provisioned. Please consider using an alternate region such as lhr"

const deprecatedForPlacement = "the requested region is deprecated for placement. See `fly platform regions` for alternatives"

// Get the wrapped error launch sees from the placements endpoint.
func placementAPIError(t *testing.T, code any, message string) error {
	t.Helper()
	body := map[string]any{"error": message}
	if code != nil {
		body["status"] = code
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/platform/placements", r.URL.Path)
		w.WriteHeader(http.StatusBadRequest)
		assert.NoError(t, json.NewEncoder(w).Encode(body))
	}))
	defer server.Close()
	t.Setenv("FLY_FLAPS_BASE_URL", server.URL)
	client, err := flaps.NewWithOptions(t.Context(), flaps.NewClientOpts{})
	require.NoError(t, err)
	_, err = client.GetPlacements(t.Context(), &flaps.GetPlacementsRequest{Region: "cdg", Org: "personal", Count: 2})
	var fe *flaps.FlapsError
	require.ErrorAs(t, err, &fe)
	require.Equal(t, http.StatusBadRequest, fe.ResponseStatusCode)
	require.Equal(t, message, fe.Error())

	return err
}

func TestPlacementRefusalRequiresSingleDifferentRegion(t *testing.T) {
	err := placementAPIError(t, "deprecated_region", deprecatedForPlacement+" or choose lhr explicitly")
	for _, requested := range []string{"any", "usa", "cdg,ord", "us", "lhr"} {
		assert.Empty(t, placementRetryRegion(requested, err), requested)
	}
}

func placementRefusal(status int, message string) error {
	return fmt.Errorf("failed to get placements: %w", &flaps.FlapsError{
		ResponseStatusCode: status, OriginalError: errors.New(message),
	})
}

func TestLaunchDeprecatedRegionHeadless(t *testing.T) {
	suggested := deprecatedForPlacement + " or choose lhr explicitly"
	placement := placementAPIError(t, "deprecated_region", suggested)
	refusal := placementAPIError(t, nil, deprecatedCDG)
	generic := placementRefusal(400, "Region cdg is deprecated and cannot have new resources provisioned. Please use an alternative region (see `fly platform regions`).")
	lhr := fly.Region{Code: "lhr", Name: "London"}
	paid := fly.Region{Code: "lhr", Name: "London", RequiresPaidPlan: true}
	for _, tc := range []struct {
		name     string
		err      error
		check    string
		region   fly.Region
		paid     bool
		count    int
		wantHint bool
	}{
		{"placement suggestion", placement, "lhr", lhr, false, 2, true},
		{"placement without suggestion", placementAPIError(t, "deprecated_region", deprecatedForPlacement), "any", lhr, false, 2, true},
		{"invalid suggestion", placementAPIError(t, "deprecated_region", suggested+"!"), "", lhr, false, 0, false},
		{"conflicting status", placementAPIError(t, "invalid_region", deprecatedCDG), "", lhr, false, 0, false},
		{"malformed status", placementAPIError(t, 42, deprecatedCDG), "", lhr, false, 0, false},
		{"unrelated status", placementAPIError(t, "placement_region_limit", suggested), "", lhr, false, 0, false},
		{"missing status", placementAPIError(t, nil, suggested), "", lhr, false, 0, false},
		{"joined placement failure", errors.Join(placement, errors.New("lookup failed")), "", lhr, false, 0, false},
		{"suggested region", refusal, "lhr", lhr, false, 2, true},
		{"no suggestion", generic, "any", lhr, false, 2, true},
		{"paid plan", refusal, "lhr", paid, true, 2, true},
		{"paid plan required", refusal, "lhr", paid, false, 2, false},
		{"also deprecated", refusal, "lhr", fly.Region{Code: "lhr", Deprecated: true}, false, 2, false},
		{"not listed", refusal, "lhr", fly.Region{Code: "ord"}, false, 2, false},
		{"not enough for HA", refusal, "lhr", lhr, false, 1, false},
		{"wrong status", placementRefusal(500, deprecatedCDG), "", lhr, false, 0, false},
		{"another failure", errors.Join(refusal, errors.New("lookup failed")), "", lhr, false, 0, false},
		{"unrelated text", errors.New(deprecatedCDG), "", lhr, false, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := newBuildManifestCtx(t)
			require.NoError(t, flag.FromContext(ctx).Parse([]string{"--region", "cdg", "--yes", "--ha"}))
			ios := iostreams.FromContext(ctx)
			ios.SetStdinTTY(true)
			ios.SetStdoutTTY(true)
			org := &uiex.Organization{Slug: "personal", InternalNumericID: 7, PaidPlan: tc.paid}
			guest := &fly.MachineGuest{MemoryMB: 768}
			checkOrg := authtest.Organization(t, 7)
			var asked []string
			client := &mock.FlapsClient{
				GetPlacementsFunc: func(ctx context.Context, req *flaps.GetPlacementsRequest) ([]flaps.RegionPlacement, error) {
					checkOrg(ctx)
					asked = append(asked, req.Region)
					if len(asked) == 1 {
						return nil, tc.err
					}
					require.Equal(t, &flaps.GetPlacementsRequest{Org: org.Slug, Region: tc.check, Count: 2, ComputeRequirements: guest}, req)

					return []flaps.RegionPlacement{{Region: "lhr", Count: tc.count}}, nil
				},
				GetRegionsFunc: func(ctx context.Context) (*flaps.RegionData, error) {
					checkOrg(ctx)
					return &flaps.RegionData{Regions: []fly.Region{tc.region}}, nil
				},
			}
			ctx = flapsutil.NewContextWithClient(ctx, client)
			region, _, err := determineRegion(ctx, appconfig.NewConfig(), org, guest, true)
			require.ErrorIs(t, err, tc.err)
			assert.Equal(t, "cdg", region)
			want := []string{"cdg"}
			if tc.check != "" {
				want = append(want, tc.check)
			}
			assert.Equal(t, want, asked)
			if tc.wantHint {
				assert.Contains(t, flyerr.GetErrorSuggestion(err), "--region lhr")
			} else {
				assert.Empty(t, flyerr.GetErrorSuggestion(err))
			}
		})
	}
}
