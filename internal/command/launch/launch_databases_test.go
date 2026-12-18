package launch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/command/launch/plan"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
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

func TestManagedPostgresRecoveryError(t *testing.T) {
	limitErr := fmt.Errorf("failed creating managed postgres cluster: %w",
		flapsError(http.StatusUnprocessableEntity,
			"The Free plan includes 1 Managed Postgres cluster. Delete one or upgrade to Pay As You Go to create another."))
	err := managedPostgresRecoveryError(limitErr, "my-app")
	assert.ErrorIs(t, err, limitErr)
	// At the plan limit, attaching the existing cluster is the recovery
	// that can succeed; creating (or destroying a failed cluster first)
	// cannot.
	assert.Contains(t, err.Error(), "fly mpg attach <cluster> -a my-app")
	assert.NotContains(t, err.Error(), "fly mpg destroy")
	assert.NotContains(t, err.Error(), "run `fly mpg create` first")

	otherErr := errors.New("cluster creation failed")
	err = managedPostgresRecoveryError(otherErr, "my-app")
	assert.ErrorIs(t, err, otherErr)
	assert.Contains(t, err.Error(), "fly mpg attach <cluster> -a my-app")
	assert.Contains(t, err.Error(), "run `fly mpg create` first")
	assert.Contains(t, err.Error(), "fly mpg destroy <cluster> --yes")
}
