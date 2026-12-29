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

func TestRolesAddMemberPicks(t *testing.T) {
	ctx, _, _ := manageTestContext(t, false)
	setFlags(t, ctx, map[string]string{"role": "analytics"})
	ctx, input, stdout := withKeys(ctx, keyDown, keyEnter)
	var calls []string
	client := memberMock(t, nil, &calls)
	client.ListManagedPostgresUsersWithSupportFunc = func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
		return flaps.ManagedPostgresUserList{Users: []flaps.ManagedPostgresUser{{Username: "alice", Role: flaps.ManagedPostgresUserRoleWriter}}}, nil
	}
	client.ListManagedPostgresRolesFunc = func(context.Context, string) (flaps.ManagedPostgresRoleList, error) {
		return flaps.ManagedPostgresRoleList{Roles: []flaps.ManagedPostgresRole{{Name: "analytics"}, {Name: "ops"}}}, nil
	}
	ctx = flapsutil.NewContextWithClient(ctx, client)

	require.NoError(t, RunRolesAddMember(ctx, "mpg-123"))
	require.Equal(t, []string{"analytics/ops"}, calls)
	require.Contains(t, stdout.String(), "Select the member to add:")
	require.Empty(t, input.keys)
}

// A cluster whose only group role is the chosen one, with no users, has
// nothing to add.
func TestRolesAddMemberWithNothingToAdd(t *testing.T) {
	ctx, _, _ := manageTestContext(t, false)
	setFlags(t, ctx, map[string]string{"role": "analytics"})
	ctx, input, _ := withKeys(ctx)
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		ListManagedPostgresUsersWithSupportFunc: func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
			return flaps.ManagedPostgresUserList{}, nil
		},
		ListManagedPostgresRolesFunc: func(context.Context, string) (flaps.ManagedPostgresRoleList, error) {
			return flaps.ManagedPostgresRoleList{Roles: []flaps.ManagedPostgresRole{{Name: "analytics"}}}, nil
		},
	})

	require.EqualError(t, RunRolesAddMember(ctx, "mpg-123"), "no users to add in cluster mpg-123; create one with fly mpg users create")
	require.Empty(t, input.keys)
}

func TestRolesRemoveMemberPicksAndConfirms(t *testing.T) {
	for answer, want := range map[string][]string{"n": nil, "y": {"ops/bob"}} {
		t.Run(answer, func(t *testing.T) {
			ctx, _, _ := manageTestContext(t, false)
			keys := append([]string{keyDown, keyEnter, keyDown, keyEnter}, confirmKeys(answer)...)
			ctx, input, stdout := withKeys(ctx, keys...)
			var calls []string
			client := memberMock(t, nil, &calls)
			client.ListManagedPostgresRolesFunc = func(context.Context, string) (flaps.ManagedPostgresRoleList, error) {
				return flaps.ManagedPostgresRoleList{Roles: []flaps.ManagedPostgresRole{{Name: "analytics"}, {Name: "ops", MemberCount: 2}}}, nil
			}
			client.ListManagedPostgresRoleMembersFunc = func(_ context.Context, _, role string) ([]flaps.ManagedPostgresRoleMember, error) {
				require.Equal(t, "ops", role)

				return []flaps.ManagedPostgresRoleMember{{Name: "alice"}, {Name: "bob"}}, nil
			}
			ctx = flapsutil.NewContextWithClient(ctx, client)

			require.NoError(t, RunRolesRemoveMember(ctx, "mpg-123"))
			require.Equal(t, want, calls)
			require.Contains(t, stdout.String(), "Remove bob from group role ops in cluster mpg-123?")
			require.Empty(t, input.keys)
		})
	}
}

func TestRolesRemoveMemberWithNoMembers(t *testing.T) {
	ctx, _, _ := manageTestContext(t, false)
	setFlags(t, ctx, map[string]string{"role": "ops"})
	ctx, input, _ := withKeys(ctx)
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{ListManagedPostgresRoleMembersFunc: func(context.Context, string, string) ([]flaps.ManagedPostgresRoleMember, error) {
		return nil, nil
	}})

	require.EqualError(t, RunRolesRemoveMember(ctx, "mpg-123"), "group role ops has no members in cluster mpg-123")
	require.Empty(t, input.keys)
}
