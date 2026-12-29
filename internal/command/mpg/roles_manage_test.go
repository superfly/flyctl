package mpg

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
)

func TestRolesMembersJSONNeedsRoleBeforeLookup(t *testing.T) {
	cmd := newRolesMembers()
	require.NoError(t, cmd.Flags().Parse([]string{"mpg-123"}))
	ctx := flagctx.NewContext(setupTestContext(), cmd.Flags())
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: true})
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		GetManagedPostgresClusterFunc: func(context.Context, string) (flaps.ManagedPostgresCluster, error) {
			t.Error("the cluster was looked up")

			return flaps.ManagedPostgresCluster{ID: "mpg-123"}, nil
		},
		ListManagedPostgresRoleMembersFunc: func(context.Context, string, string) ([]flaps.ManagedPostgresRoleMember, error) {
			t.Error("the members were listed")

			return nil, nil
		},
	})

	require.EqualError(t, runRolesMembers(ctx), "role must be specified with --role flag when using --json")
}
