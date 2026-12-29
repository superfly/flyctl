//go:build !windows

package cmdv2

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
)

func TestRolesMembersWithNoGroupRoles(t *testing.T) {
	ctx, _, _ := manageTestContext(t, false)
	ctx, input, _ := withKeys(ctx)
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{ListManagedPostgresRolesFunc: func(context.Context, string) (flaps.ManagedPostgresRoleList, error) {
		return flaps.ManagedPostgresRoleList{}, nil
	}})

	require.EqualError(t, RunRolesMembers(ctx, "mpg-123"), "no group roles in cluster mpg-123")
	require.Empty(t, input.keys)
}
