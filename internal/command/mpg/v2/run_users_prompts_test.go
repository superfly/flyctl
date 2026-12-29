//go:build !windows

package cmdv2

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/mock"
	mpgv2 "github.com/superfly/flyctl/internal/uiex/mpg/v2"
)

// A limited user picked from the list is refused before any write: the list
// already says it is limited.
func TestSetRoleRefusesPickedLimitedUser(t *testing.T) {
	ctx, _, _ := usersTestContext(t, false)
	require.NoError(t, flag.SetString(ctx, "role", "reader"))
	ctx, input, _ := withKeys(ctx, keyEnter)
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		ListManagedPostgresUsersWithSupportFunc: func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
			return flaps.ManagedPostgresUserList{Users: []flaps.ManagedPostgresUser{{Username: "analyst", Role: flaps.ManagedPostgresUserRoleCustom, Roles: []string{}, DatabasesLimited: true, Databases: []string{"app1"}}}}, nil
		},
		UpdateManagedPostgresUserRoleFunc: func(context.Context, string, string, flaps.UpdateManagedPostgresUserRoleRequest) error {
			t.Fatal("update called")

			return nil
		},
	})

	err := RunUsersSetRole(ctx, "mpg-123")
	require.EqualError(t, err, "user analyst is limited to some databases, and only custom users can be")
	require.Equal(t, "Give it every database first: fly mpg users set-databases mpg-123 --username analyst --all-databases", flyerr.GetErrorSuggestion(err))
	require.Empty(t, input.keys)
}

// A custom user picked from the list is not listed again to name the access
// that holds it back.
func TestSetRoleNamesPickedUsersAccess(t *testing.T) {
	ctx, _, _ := usersTestContext(t, false)
	require.NoError(t, flag.SetString(ctx, "role", "reader"))
	ctx, input, _ := withKeys(ctx, keyEnter)
	lists := 0
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		ListManagedPostgresUsersWithSupportFunc: func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
			lists++

			return flaps.ManagedPostgresUserList{Users: []flaps.ManagedPostgresUser{{Username: "analyst", Role: flaps.ManagedPostgresUserRoleCustom, Roles: []string{}}}}, nil
		},
		ListManagedPostgresAccessFunc: func(context.Context, string, string) ([]flaps.ManagedPostgresAccess, error) {
			return []flaps.ManagedPostgresAccess{{Database: "app", Level: flaps.ManagedPostgresAccessLevelRead}}, nil
		},
		UpdateManagedPostgresUserRoleFunc: func(context.Context, string, string, flaps.UpdateManagedPostgresUserRoleRequest) error {
			return apiAnswer(400, `{"error":"a refusal"}`)
		},
	})

	err := RunUsersSetRole(ctx, "mpg-123")
	require.EqualError(t, err, "failed to update user role: a refusal")
	require.Equal(t, "Remove its access first with fly mpg users revoke. It has: app (read)", flyerr.GetErrorSuggestion(err))
	require.Equal(t, 1, lists)
	require.Empty(t, input.keys)
}

// The question says what the user can lose, as far as that is known.
func TestSetRoleCustomQuestion(t *testing.T) {
	const mayLose = "Change app_user to custom in cluster mpg-123? It may lose access it has through schema public or its current role."
	for _, tt := range []struct {
		name  string
		users []flaps.ManagedPostgresUser
		want  string
	}{
		{
			name:  "built-in role",
			users: []flaps.ManagedPostgresUser{{Username: "app_user", Role: flaps.ManagedPostgresUserRoleWriter}},
			want:  "Change app_user from writer to custom in cluster mpg-123? It loses all access until you give it some with fly mpg users grant.",
		},
		{name: "no built-in role", users: []flaps.ManagedPostgresUser{{Username: "app_user"}}, want: mayLose},
		{name: "not listed", want: mayLose},
	} {
		for answer, wantUpdates := range map[string]int{"n": 0, "y": 1} {
			t.Run(tt.name+"/"+answer, func(t *testing.T) {
				ctx, _, _ := usersTestContext(t, false)
				require.NoError(t, flag.SetString(ctx, "username", "app_user"))
				require.NoError(t, flag.SetString(ctx, "role", "custom"))
				ctx, input, stdout := withKeys(ctx, confirmKeys(answer)...)
				updates := 0
				ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
					ListManagedPostgresUsersWithSupportFunc: func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
						return flaps.ManagedPostgresUserList{Users: tt.users}, nil
					},
					UpdateManagedPostgresUserRoleFunc: func(context.Context, string, string, flaps.UpdateManagedPostgresUserRoleRequest) error {
						updates++

						return nil
					},
				})

				require.NoError(t, RunUsersSetRole(ctx, "mpg-123"))
				require.Contains(t, stdout.String(), tt.want)
				require.Equal(t, wantUpdates, updates)
				require.Empty(t, input.keys)
			})
		}
	}
}

// The role question offers custom only when the cluster supports it, and
// still offers it when the users can't be listed.
func TestCreateRoleQuestion(t *testing.T) {
	for _, tt := range []struct {
		name     string
		listErr  error
		keys     []string
		wantRole string
	}{
		// Three times down among three choices is back at the first one.
		{name: "without custom", keys: []string{keyDown, keyDown, keyDown, keyEnter}, wantRole: "schema_admin"},
		// The last Enter answers the question about databases.
		{name: "role question when the list fails", listErr: errors.New("list boom"), keys: []string{keyDown, keyDown, keyDown, keyEnter, keyEnter}, wantRole: "custom"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _, _ := usersTestContext(t, false)
			require.NoError(t, flag.SetString(ctx, "username", "x"))
			ctx, input, _ := withKeys(ctx, tt.keys...)
			var got []string
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				ListManagedPostgresUsersWithSupportFunc: func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
					return flaps.ManagedPostgresUserList{CustomUsersSupported: false}, tt.listErr
				},
				CreateManagedPostgresUserFunc: func(_ context.Context, _ string, req flaps.CreateManagedPostgresUserRequest) (flaps.ManagedPostgresUser, error) {
					got = append(got, req.Role)

					return flaps.ManagedPostgresUser{Username: req.Username, Role: flaps.ManagedPostgresUserRole(req.Role)}, nil
				},
			})
			ctx = mpgv2.NewContextWithClient(ctx, nil)

			require.NoError(t, RunUsersCreate(ctx, "mpg-123"))
			require.Equal(t, []string{tt.wantRole}, got)
			require.Empty(t, input.keys)
		})
	}
}

// A custom user's databases are only asked about when no flag names them.
func TestCreateCustomUserDatabasesQuestion(t *testing.T) {
	for _, tt := range []struct {
		name  string
		flags map[string]string
		keys  []string
		want  []string
	}{
		{name: "no flag asks", keys: []string{keyEnter}},
		{name: "--all-databases", flags: map[string]string{"all-databases": "true"}},
		{name: "--database", flags: map[string]string{"database": "app1"}, want: []string{"app1"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _, _ := usersTestContext(t, false)
			setFlags(t, ctx, map[string]string{"username": "x", "role": "custom"})
			setFlags(t, ctx, tt.flags)
			ctx, input, stdout := withKeys(ctx, tt.keys...)
			var requests []flaps.CreateManagedPostgresUserRequest
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{CreateManagedPostgresUserFunc: func(_ context.Context, _ string, req flaps.CreateManagedPostgresUserRequest) (flaps.ManagedPostgresUser, error) {
				requests = append(requests, req)

				return flaps.ManagedPostgresUser{Username: req.Username, Role: flaps.ManagedPostgresUserRole(req.Role)}, nil
			}})
			ctx = mpgv2.NewContextWithClient(ctx, nil)

			require.NoError(t, RunUsersCreate(ctx, "mpg-123"))
			require.Equal(t, []flaps.CreateManagedPostgresUserRequest{{Username: "x", Role: "custom", Databases: tt.want}}, requests)
			require.Equal(t, len(tt.keys) > 0, strings.Contains(stdout.String(), "Which databases can the user connect to?"))
			require.Empty(t, input.keys)
		})
	}
}

// A picked user that is limited to no database stops connect before the
// database question: nothing it could answer would work.
func TestRunConnectLimitedUserWithoutDatabases(t *testing.T) {
	flags := pflag.NewFlagSet("connect", pflag.ContinueOnError)
	flags.String("username", "", "")
	flags.String("database", "", "")
	flags.StringArray("command", nil, "")
	flags.StringArray("file", nil, "")
	ctx := flagctx.NewContext(context.Background(), flags)
	ctx, input, _ := withKeys(ctx, keyEnter)
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{ListManagedPostgresUsersWithSupportFunc: func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
		return flaps.ManagedPostgresUserList{Users: []flaps.ManagedPostgresUser{{Username: "analyst", Role: flaps.ManagedPostgresUserRoleCustom, DatabasesLimited: true}}}, nil
	}})
	// The older API has nothing to list with: a call to it would panic.
	ctx = mpgv2.NewContextWithClient(ctx, &mock.MpgV2Client{})

	err := RunConnect(ctx, "mpg-123", "org", "16380", "psql")
	require.EqualError(t, err, "user analyst can't connect to any database; give it some with fly mpg users set-databases")
	require.Empty(t, input.keys)
}
