package launch

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command/launch/plan"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/iostreams"
)

func TestLaunchPostgresAllocationRecovery(t *testing.T) {
	stop := errors.New("allocation failed")
	later := &flaps.FlapsError{ResponseStatusCode: 503, OriginalError: errors.New("secret update failed")}
	launch := func(t *testing.T, updateErr error) error {
		t.Helper()
		ios, _, _, _ := iostreams.Test()
		ctx := iostreams.NewContext(t.Context(), ios)
		flags := New().Flags()
		if updateErr != nil {
			require.NoError(t, flags.Parse([]string{"--secret", "COLOR=blue"}))
		}
		ctx = flag.NewContext(ctx, flags)
		ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
			GetLatestImageTagFunc: func(context.Context, string, *string) (string, error) { return "pg-image", nil },
		})
		ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
			GetAppFunc: func(_ context.Context, name string) (*flaps.App, error) {
				if name == "db" {
					return nil, flaps.ErrFlapsNotFound
				}
				return &flaps.App{Name: name, Network: "pgnet", Organization: flaps.AppOrganizationInfo{InternalNumericID: 7}}, nil
			},
			CreateAppFunc: func(_ context.Context, req flaps.CreateAppRequest) (*flaps.App, error) {
				return &flaps.App{Name: req.Name}, nil
			},
			UpdateAppSecretsFunc: func(_ context.Context, name string, _ map[string]*string) (*fly.UpdateAppSecretsResp, error) {
				require.Equal(t, "consumer", name)
				return nil, updateErr
			},
			WaitForAppFunc: func(context.Context, string) error { return nil },
			AssignIPFunc: func(context.Context, string, flaps.AssignIPRequest) (*flaps.AssignIPResponse, error) {
				return nil, stop
			},
		})
		dir := t.TempDir()
		state := &launchState{
			workingDir:     dir,
			configPath:     filepath.Join(dir, "fly.toml"),
			planBuildCache: planBuildCache{appConfig: appconfig.NewConfig()},
			cache: map[string]any{
				"org,team": &uiex.Organization{Slug: "team", InternalNumericID: 7},
				"regions":  []fly.Region{{Code: "iad"}},
			},
		}
		state.Plan = &plan.LaunchPlan{OrgSlug: "team", RegionCode: "iad", AppName: "consumer"}
		state.Plan.Postgres.FlyPostgres = &plan.FlyPostgresPlan{AppName: "db", VmSize: "shared-cpu-1x", DiskSizeGB: 2, Nodes: 1}

		err := state.Launch(ctx)
		require.ErrorIs(t, err, stop)
		require.FileExists(t, state.configPath)
		msg := err.Error() + "\n" + flyerr.GetErrorSuggestion(err)
		assert.Equal(t, 1, strings.Count(msg, "fly ips list -a db"), msg)
		assert.NotContains(t, msg, "fly postgres attach")
		assert.NotContains(t, msg, "fly postgres list")
		assert.NotContains(t, msg, "command above")

		return err
	}

	t.Run("allocation failed", func(t *testing.T) {
		err := launch(t, nil)
		require.ErrorContains(t, err, "`fly deploy` won't retry these provisioning steps")
	})
	t.Run("a later error has an empty suggestion", func(t *testing.T) {
		err := launch(t, later)
		require.ErrorIs(t, err, later)
	})
	t.Run("a later error has its own suggestion", func(t *testing.T) {
		err := launch(t, flyerr.WithSuggestion(later, "retry the secret update"))
		require.ErrorIs(t, err, later)
		require.Equal(t, "retry the secret update", flyerr.GetErrorSuggestion(err))
	})
}

func TestPostgresAttachKeepsSpecificRecovery(t *testing.T) {
	cause := errors.New("no active machines found")
	err := attachFailed(flyerr.WithSuggestion(cause, "check the Machines"), postgresAttachRetry("db", "consumer", false))
	require.ErrorIs(t, err, errPostgresAttach)
	require.ErrorIs(t, err, cause)
	require.Equal(t, "check the Machines", flyerr.GetErrorSuggestion(err))
	require.NotContains(t, err.Error(), "fly postgres attach")
}

func ctxWithApp(app *flaps.App, err error) context.Context {
	return flapsutil.NewContextWithClient(context.Background(), &mock.FlapsClient{
		GetAppFunc: func(_ context.Context, name string) (*flaps.App, error) {
			return app, err
		},
	})
}

func TestNewFlyPostgresClusterParamsUsesAppNetwork(t *testing.T) {
	pgPlan := &plan.FlyPostgresPlan{AppName: "my-app-db", Nodes: 1}

	params, err := newFlyPostgresClusterParams(ctxWithApp(&flaps.App{Name: "my-app", Organization: flaps.AppOrganizationInfo{InternalNumericID: 7}, Network: "custom"}, nil), pgPlan, "my-app", 7)
	require.NoError(t, err)
	assert.Equal(t, "custom", params.Network)
	assert.Equal(t, "my-app-db", params.Name)
}

func TestNewFlyPostgresClusterParamsDefaultNetwork(t *testing.T) {
	pgPlan := &plan.FlyPostgresPlan{AppName: "my-app-db"}

	for _, network := range []string{"", "default"} {
		params, err := newFlyPostgresClusterParams(ctxWithApp(&flaps.App{Name: "my-app", Organization: flaps.AppOrganizationInfo{InternalNumericID: 7}, Network: network}, nil), pgPlan, "my-app", 7)
		require.NoError(t, err)
		assert.Empty(t, params.Network)
	}
}

func TestNewFlyPostgresClusterParamsAppLookupError(t *testing.T) {
	_, err := newFlyPostgresClusterParams(ctxWithApp(nil, errors.New("boom")), &plan.FlyPostgresPlan{}, "my-app", 7)
	require.ErrorContains(t, err, "my-app")
}

func TestNewFlyPostgresClusterParamsChecksPlanOrganization(t *testing.T) {
	for _, id := range []int32{0, 8} {
		app := &flaps.App{Name: "my-app", Network: "shared-name", Organization: flaps.AppOrganizationInfo{InternalNumericID: id}}
		params, err := newFlyPostgresClusterParams(ctxWithApp(app, nil), &plan.FlyPostgresPlan{}, "my-app", 7)
		require.ErrorContains(t, err, "organization")
		require.Nil(t, params)
	}
}
