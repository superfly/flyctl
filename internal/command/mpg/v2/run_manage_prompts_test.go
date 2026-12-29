//go:build !windows

package cmdv2

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	mpgv2 "github.com/superfly/flyctl/internal/uiex/mpg/v2"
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

func TestAccessGrantPicks(t *testing.T) {
	ctx, _, _ := manageTestContext(t, false)
	ctx, input, stdout := withKeys(ctx, keyEnter, keyDown, keyEnter, keyDown, keyEnter)
	var requests []flaps.SetManagedPostgresAccessRequest
	// No databases list: the user is limited, so only its databases are
	// offered.
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		ListManagedPostgresUsersWithSupportFunc: func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
			return flaps.ManagedPostgresUserList{Users: []flaps.ManagedPostgresUser{
				{Username: "w", Role: flaps.ManagedPostgresUserRoleWriter},
				{Username: "analyst", Role: flaps.ManagedPostgresUserRoleCustom, DatabasesLimited: true, Databases: []string{"app1", "app2"}},
			}}, nil
		},
		SetManagedPostgresAccessFunc: func(_ context.Context, _ string, req flaps.SetManagedPostgresAccessRequest) error {
			requests = append(requests, req)

			return nil
		},
	})

	require.NoError(t, RunAccessGrant(ctx, "mpg-123", GranteeUser))
	require.Equal(t, []flaps.SetManagedPostgresAccessRequest{{Grantee: "analyst", Database: "app2", Level: flaps.ManagedPostgresAccessLevelReadWrite}}, requests)
	require.Contains(t, stdout.String(), "Select database:")
	require.Contains(t, stdout.String(), "Select access level:")
	require.Empty(t, input.keys)
}

func TestAccessGrantPicksFromEveryDatabase(t *testing.T) {
	ctx, _, _ := manageTestContext(t, false)
	setFlags(t, ctx, map[string]string{"role": "analytics", "level": "read"})
	ctx, input, _ := withKeys(ctx, keyDown, keyEnter)
	var databases []string
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		ListManagedPostgresDatabasesFunc: func(context.Context, string) ([]flaps.ManagedPostgresDatabase, error) {
			return []flaps.ManagedPostgresDatabase{{Name: "app"}, {Name: "billing"}}, nil
		},
		SetManagedPostgresAccessFunc: func(_ context.Context, _ string, req flaps.SetManagedPostgresAccessRequest) error {
			databases = append(databases, req.Database)

			return nil
		},
	})
	ctx = mpgv2.NewContextWithClient(ctx, &mock.MpgV2Client{})

	require.NoError(t, RunAccessGrant(ctx, "mpg-123", GranteeRole))
	require.Equal(t, []string{"billing"}, databases)
	require.Empty(t, input.keys)
}

func TestAccessGrantWithNoDatabaseToPick(t *testing.T) {
	for _, tt := range []struct {
		name    string
		kind    GranteeKind
		keys    []string
		wantErr string
	}{
		{name: "limited to no database", kind: GranteeUser, keys: []string{keyEnter}, wantErr: "user analyst can't connect to any database; give it some with fly mpg users set-databases"},
		{name: "no databases", kind: GranteeRole, wantErr: "no databases found in cluster mpg-123"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _, _ := manageTestContext(t, false)
			if tt.kind == GranteeRole {
				setFlags(t, ctx, map[string]string{"role": "analytics"})
			}
			ctx, input, _ := withKeys(ctx, tt.keys...)
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				ListManagedPostgresUsersWithSupportFunc: func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
					return flaps.ManagedPostgresUserList{Users: []flaps.ManagedPostgresUser{
						{Username: "analyst", Role: flaps.ManagedPostgresUserRoleCustom, DatabasesLimited: true},
					}}, nil
				},
				ListManagedPostgresDatabasesFunc: func(context.Context, string) ([]flaps.ManagedPostgresDatabase, error) {
					return nil, nil
				},
			})
			ctx = mpgv2.NewContextWithClient(ctx, &mock.MpgV2Client{})

			require.EqualError(t, RunAccessGrant(ctx, "mpg-123", tt.kind), tt.wantErr)
			require.Empty(t, input.keys)
		})
	}
}

func TestAccessRevokePicks(t *testing.T) {
	for answer, want := range map[string][]string{"n": nil, "y": {"analytics billing reports"}} {
		t.Run(answer, func(t *testing.T) {
			ctx, _, _ := manageTestContext(t, false)
			setFlags(t, ctx, map[string]string{"role": "analytics"})
			ctx, input, stdout := withKeys(ctx, append([]string{keyDown, keyEnter}, confirmKeys(answer)...)...)
			var removed []string
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				ListManagedPostgresAccessFunc: func(context.Context, string, string) ([]flaps.ManagedPostgresAccess, error) {
					return []flaps.ManagedPostgresAccess{
						{Database: "app", Level: flaps.ManagedPostgresAccessLevelRead},
						{Database: "billing", Schema: fly.Pointer("reports"), Level: flaps.ManagedPostgresAccessLevelReadWrite},
					}, nil
				},
				RemoveManagedPostgresAccessFunc: func(_ context.Context, _, grantee, database string, schema *string) error {
					require.NotNil(t, schema)
					removed = append(removed, grantee+" "+database+" "+*schema)

					return nil
				},
			})

			require.NoError(t, RunAccessRevoke(ctx, "mpg-123", GranteeRole))
			require.Equal(t, want, removed)
			require.Contains(t, stdout.String(), "billing.reports (read_write)")
			require.Contains(t, stdout.String(), "Remove analytics's access to schema reports of database billing in cluster mpg-123?")
			require.Empty(t, input.keys)
		})
	}
}

func TestAccessRevokeWithNothingToRemove(t *testing.T) {
	ctx, _, _ := manageTestContext(t, false)
	setFlags(t, ctx, map[string]string{"role": "analytics"})
	ctx, input, _ := withKeys(ctx)
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{ListManagedPostgresAccessFunc: func(context.Context, string, string) ([]flaps.ManagedPostgresAccess, error) {
		return nil, nil
	}})

	require.EqualError(t, RunAccessRevoke(ctx, "mpg-123", GranteeRole), "analytics has no access to remove in cluster mpg-123")
	require.Empty(t, input.keys)
}
