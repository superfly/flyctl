package launch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/command/launch/plan"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/requestauth/authtest"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

// fly launch has no flag for the Postgres version, so the request it sends
// decides what every launched cluster runs.
func TestManagedPostgresClusterRequest(t *testing.T) {
	got := managedPostgresClusterRequest("my-org", &plan.ManagedPostgresPlan{
		DbName:   "db",
		Region:   "iad",
		Plan:     "basic",
		DiskSize: 10,
	})

	assert.Equal(t, flaps.CreateManagedPostgresClusterRequest{
		OrgSlug:        "my-org",
		Name:           "db",
		Region:         "iad",
		Plan:           "basic",
		DiskSizeGB:     10,
		PGMajorVersion: "17",
	}, got)
}

func TestLaunchChecksManagedPostgresBeforeCreatingApp(t *testing.T) {
	for _, tc := range []struct {
		block    string
		want     string
		now      bool
		wantHint string
	}{
		{"at_limit", "cluster limit", false, "fly mpg list --org personal"},
		{"at_limit", "cluster limit", true, "drop --now"},
		{"plan_unavailable", "basic", false, "fly mpg plans --org personal"},
	} {
		t.Run(fmt.Sprintf("%s/now=%t", tc.block, tc.now), func(t *testing.T) {
			env := newManifestEnv()
			env.org.InternalNumericID = 7
			res, err := env.buildManifestFrom(t, "my-app", dockerfileApp, "--no-deploy", "--db=mpg", "-y", fmt.Sprintf("--now=%t", tc.now))
			require.NoError(t, err)
			assertOrg := authtest.Organization(t, 7)
			client := uiexutil.ClientFromContext(res.ctx).(*mock.UiexClient)
			client.GetManagedPostgresLaunchBlockFunc = func(ctx context.Context, slug, pgPlan string) (string, error) {
				assertOrg(ctx)
				assert.Equal(t, env.org.RawSlug, slug)
				assert.Equal(t, "basic", pgPlan)
				return tc.block, nil
			}

			_, err = launchPlan(t, res)
			require.ErrorContains(t, err, tc.want)
			assert.Empty(t, env.created)
			hint := flyerr.GetErrorSuggestion(err)
			assert.Contains(t, hint, tc.wantHint)
			assert.Contains(t, hint, "--no-db --no-deploy")
			assert.Contains(t, hint, "fly mpg attach")
			assert.NoFileExists(t, filepath.Join(res.dir, "fly.toml"))
		})
	}
}

func TestLaunchManagedPostgresCheckUnavailable(t *testing.T) {
	for _, cancelLaunch := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel launch=%t", cancelLaunch), func(t *testing.T) {
			env := newManifestEnv()
			res, err := env.buildManifestFrom(t, "my-app", nil, "--db=mpg", "--no-deploy", "-y")
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(res.ctx)
			defer cancel()
			res.ctx = ctx
			client := uiexutil.ClientFromContext(ctx).(*mock.UiexClient)
			client.GetManagedPostgresLaunchBlockFunc = func(check context.Context, _, _ string) (string, error) {
				_, bounded := check.Deadline()
				assert.True(t, bounded)
				if cancelLaunch {
					cancel()

					return "", check.Err()
				}

				return "", context.DeadlineExceeded
			}
			atCreate := errors.New("reached app creation")
			flapsutil.ClientFromContext(ctx).(*mock.FlapsClient).CreateAppFunc = func(context.Context, flaps.CreateAppRequest) (*flaps.App, error) {
				return nil, atCreate
			}
			_, err = launchPlan(t, res)
			if cancelLaunch {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.ErrorIs(t, err, atCreate)
			}
		})
	}
}

func TestLaunchManagedPostgresRefused(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		body        string
		planRefusal bool
	}{
		{"limit", 400, `{"error":"The Free plan includes 1 Managed Postgres cluster. Delete one or upgrade your organization's plan to create another."}`, true},
		{"custom limit", 400, `{"error":"The Free plan includes 2 Managed Postgres clusters. Delete one or upgrade your organization's plan to create another."}`, true},
		{"legacy limit", 422, "The Free plan includes 1 Managed Postgres cluster. Delete one or upgrade to Pay As You Go to create another.", true},
		{"not included", 400, `{"error":"Managed Postgres isn't included in the Free plan. Upgrade your organization's plan to create a cluster."}`, true},
		{"plan restricted", 400, `{"error":"The Free plan includes Managed Postgres on the Developer Postgres plan only. Upgrade your organization's plan to use other Postgres plans."}`, true},
		{"unauthorized", 403, `{"error":"not allowed"}`, false},
		{"invalid region", 400, `{"error":"region is invalid"}`, false},
		{"invalid plan", 422, `{"error":"plan is invalid"}`, false},
		{"plan access", 422, `{"error":"plan is not available"}`, false},
		{"unrelated status", 400, `{"status":"invalid_region","error":"The Free plan includes 1 Managed Postgres cluster."}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newManifestEnv()
			res, err := env.buildManifestFrom(t, "my-app", nil, "--db=mpg", "--no-deploy", "-y")
			require.NoError(t, err)
			refusal := flapsError(tc.status, tc.body)
			creates := 0
			client := flapsutil.ClientFromContext(res.ctx).(*mock.FlapsClient)
			client.CreateManagedPostgresClusterFunc = func(_ context.Context, req flaps.CreateManagedPostgresClusterRequest) (flaps.ManagedPostgresCluster, error) {
				creates++
				assert.Equal(t, env.org.RawSlug, req.OrgSlug)
				return flaps.ManagedPostgresCluster{}, refusal
			}

			_, err = launchPlan(t, res)
			require.ErrorIs(t, err, refusal)
			assert.Len(t, env.created, 1)
			assert.Equal(t, 1, creates)
			assert.FileExists(t, filepath.Join(res.dir, "fly.toml"))
			assert.ErrorContains(t, err, "fly mpg attach <cluster> -a my-app")
			if tc.planRefusal {
				assert.ErrorContains(t, err, "fly mpg list --org personal")
				assert.NotContains(t, err.Error(), "from this launch")
				assert.NotContains(t, err.Error(), "fly mpg create")
				assert.NotContains(t, err.Error(), "fly mpg destroy")
			} else {
				assert.ErrorContains(t, err, "from this launch")
				assert.NotContains(t, err.Error(), "fly mpg list --org")
			}
		})
	}
}

func TestManagedPostgresCreateRetry(t *testing.T) {
	const refusal = "The Free plan includes 1 Managed Postgres cluster. Delete one or upgrade to Pay As You Go to create another."
	stopAtPoll := errors.New("stop at first poll")
	for _, tc := range []struct {
		name        string
		firstErr    error
		wantCreates int
	}{
		{"plan limit", flapsError(http.StatusUnprocessableEntity, refusal), 1},
		{"forbidden", flapsError(http.StatusForbidden, "not allowed"), 1},
		{"timeout", flapsError(http.StatusRequestTimeout, "timeout"), 2},
		{"rate limited", flapsError(http.StatusTooManyRequests, "rate limited"), 2},
		{"unavailable", flapsError(http.StatusServiceUnavailable, "unavailable"), 2},
		{"network error", errors.New("connection refused"), 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				creates := 0
				client := &mock.FlapsClient{
					CreateManagedPostgresClusterFunc: func(context.Context, flaps.CreateManagedPostgresClusterRequest) (flaps.ManagedPostgresCluster, error) {
						creates++
						if creates == 1 {
							return flaps.ManagedPostgresCluster{}, fmt.Errorf("failed to create Managed Postgres cluster: %w", tc.firstErr)
						}
						return flaps.ManagedPostgresCluster{ID: "cluster"}, nil
					},
					GetManagedPostgresClusterFunc: func(_ context.Context, id string) (flaps.ManagedPostgresCluster, error) {
						assert.Equal(t, "cluster", id)
						return flaps.ManagedPostgresCluster{}, stopAtPoll
					},
				}
				ios, _, out, _ := iostreams.Test()
				ctx := flapsutil.NewContextWithClient(iostreams.NewContext(t.Context(), ios), client)
				state := &launchState{cache: map[string]any{"org,team": &uiex.Organization{Slug: "team"}}}
				state.Plan = &plan.LaunchPlan{OrgSlug: "team"}
				state.Plan.Postgres.ManagedPostgres = &plan.ManagedPostgresPlan{DbName: "db"}

				err := state.createManagedPostgres(ctx)
				assert.Equal(t, tc.wantCreates, creates)
				if tc.wantCreates == 1 {
					assert.ErrorIs(t, err, tc.firstErr)
					assert.ErrorContains(t, err, tc.firstErr.Error())
					assert.NotContains(t, out.String(), "Retrying cluster creation")
				} else {
					assert.ErrorIs(t, err, stopAtPoll)
				}
			})
		})
	}
}
