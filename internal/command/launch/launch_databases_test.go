package launch

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/command/launch/plan"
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

// fly mpg plans lists performance in lowercase, but the API knows it as
// Performance (#4612), so a launch plan that copies the listed ID must still
// send the API's key.
func TestManagedPostgresClusterRequestPlanCase(t *testing.T) {
	for _, tc := range []struct{ plan, want string }{
		{"performance", "Performance"},
		{"Performance", "Performance"},
		{"developer", "dev-256"},
		{"basic", "basic"},
		{"some-future-plan", "some-future-plan"},
	} {
		got := managedPostgresClusterRequest("my-org", &plan.ManagedPostgresPlan{Plan: tc.plan})
		assert.Equal(t, tc.want, got.Plan, tc.plan)
	}
}
