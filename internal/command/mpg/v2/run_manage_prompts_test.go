//go:build !windows

package cmdv2

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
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

func TestRolesCreateAsksForName(t *testing.T) {
	ctx, _, _ := manageTestContext(t, false)
	ios, _, _ := mock.ConfirmationIO("analytics")
	ctx = iostreams.NewContext(ctx, ios)
	var names []string
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{CreateManagedPostgresRoleFunc: func(_ context.Context, _, name string) (flaps.ManagedPostgresRole, error) {
		names = append(names, name)

		return flaps.ManagedPostgresRole{Name: name}, nil
	}})

	require.NoError(t, RunRolesCreate(ctx, "mpg-123"))
	require.Equal(t, []string{"analytics"}, names)
}

func TestRolesDeleteAsks(t *testing.T) {
	for answer, want := range map[string][]string{"n": nil, "y": {"ops"}} {
		t.Run(answer, func(t *testing.T) {
			ctx, _, _ := manageTestContext(t, false)
			ctx, input, stdout := withKeys(ctx, append([]string{keyDown, keyEnter}, confirmKeys(answer)...)...)
			var deleted []string
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				ListManagedPostgresRolesFunc: func(context.Context, string) (flaps.ManagedPostgresRoleList, error) {
					return flaps.ManagedPostgresRoleList{Roles: []flaps.ManagedPostgresRole{{Name: "analytics"}, {Name: "ops"}}}, nil
				},
				DeleteManagedPostgresRoleFunc: func(_ context.Context, _, role string) error {
					deleted = append(deleted, role)

					return nil
				},
			})

			require.NoError(t, RunRolesDelete(ctx, "mpg-123"))
			require.Equal(t, want, deleted)
			require.Contains(t, stdout.String(), "Delete group role ops from cluster mpg-123?")
			require.Empty(t, input.keys)
		})
	}
}
