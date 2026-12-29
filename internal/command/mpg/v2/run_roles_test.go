package cmdv2

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/mock"
	mpgv2 "github.com/superfly/flyctl/internal/uiex/mpg/v2"
)

func rolesNotAvailable() error {
	return notUpdatedYetError("Customer roles are not available on this cluster yet")
}

func TestRunRolesList(t *testing.T) {
	const creationNote = "Group roles can't be created or given members on this cluster yet.\n"
	for _, tt := range []struct {
		name             string
		jsonOutput       bool
		roles            []flaps.ManagedPostgresRole
		creationDisabled bool
		answers          []error // one per call; the calls after them succeed
		wantCalls        int     // 1 when left out
		wantRows         [][]string
		wantOut          string
		wantJSON         string
		wantErrOut       string
		wantErr          string
	}{
		{
			name:  "table",
			roles: []flaps.ManagedPostgresRole{{Name: "Team B", MemberCount: 1}, {Name: "analytics", MemberCount: 3}, {Name: "etl"}},
			wantRows: [][]string{
				{"NAME", "MEMBERS", "ACCESS"},
				{"Team B", "1", "none"},
				{"analytics", "3", "none"},
				{"etl", "0", "none"},
			},
		},
		{name: "json", jsonOutput: true, roles: []flaps.ManagedPostgresRole{{Name: "analytics", MemberCount: 3}}, wantJSON: `[{"name":"analytics","member_count":3,"access":[]}]`},
		{
			name:      "waking cluster",
			roles:     []flaps.ManagedPostgresRole{{Name: "analytics", MemberCount: 3}, {Name: "etl"}},
			answers:   []error{apiAnswer(409, wakingBody)},
			wantCalls: 2,
			wantRows: [][]string{
				{"NAME", "MEMBERS", "ACCESS"},
				{"analytics", "3", "none"},
				{"etl", "0", "none"},
			},
			wantErrOut: wakingNotice,
		},
		{
			name:             "creation not available",
			roles:            []flaps.ManagedPostgresRole{{Name: "analytics", MemberCount: 3}},
			creationDisabled: true,
			wantRows:         [][]string{{"NAME", "MEMBERS", "ACCESS"}, {"analytics", "3", "none"}},
			wantErrOut:       creationNote,
		},
		{name: "none, creation available", roles: []flaps.ManagedPostgresRole{}, wantOut: "No group roles in cluster mpg-123\nCreate one with fly mpg roles create.\n"},
		{name: "none, creation not available", roles: []flaps.ManagedPostgresRole{}, creationDisabled: true, wantOut: "No group roles in cluster mpg-123\n", wantErrOut: creationNote},
		{name: "empty json", jsonOutput: true, roles: []flaps.ManagedPostgresRole{}, creationDisabled: true, wantJSON: `[]`},
		{name: "cluster not updated yet", answers: []error{rolesNotAvailable()}, wantErr: "failed to list roles for cluster mpg-123: Customer roles are not available on this cluster yet"},
		{name: "token of another org", answers: []error{apiAnswer(404, `{"error":"Cluster not found"}`)}, wantErr: "failed to list roles for cluster mpg-123: the cluster was not found, or your token doesn't have access to do this"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stdout, stderr := usersTestContext(t, tt.jsonOutput)
			ctx = mpgv2.WithWakeWait(ctx, mpgv2.WakeWait{Timeout: time.Minute, Interval: time.Millisecond})
			calls := 0
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				ListManagedPostgresRolesFunc: func(_ context.Context, id string) (flaps.ManagedPostgresRoleList, error) {
					calls++
					require.Equal(t, "mpg-123", id)
					if calls <= len(tt.answers) {
						return flaps.ManagedPostgresRoleList{}, tt.answers[calls-1]
					}

					return flaps.ManagedPostgresRoleList{Roles: tt.roles, RoleCreationEnabled: !tt.creationDisabled}, nil
				},
				ListManagedPostgresAccessFunc: func(context.Context, string, string) ([]flaps.ManagedPostgresAccess, error) {
					return nil, nil
				},
			})

			err := RunRolesList(ctx, "mpg-123")
			require.Equal(t, max(tt.wantCalls, 1), calls)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				require.Empty(t, flyerr.GetErrorSuggestion(err))
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.wantErrOut, stderr.String())
			if tt.wantRows != nil {
				require.Equal(t, tt.wantRows, tableCells(stdout.String()))
			}
			if tt.wantOut != "" {
				require.Equal(t, tt.wantOut, stdout.String())
			}
			if tt.wantJSON != "" {
				require.JSONEq(t, tt.wantJSON, stdout.String())
			}
		})
	}
}

func TestRunRolesListAccess(t *testing.T) {
	const (
		notYet = "This cluster doesn't report access yet.\n"
		failed = "Warning: failed to list access for analytics in cluster mpg-123: Failed to list access (status 500)\n" +
			"The access of the remaining 1 group role was not checked, so %s doesn't mean no access.\n"
	)
	analytics := []flaps.ManagedPostgresAccess{
		{Database: "app", Level: flaps.ManagedPostgresAccessLevelRead},
		{Database: "billing", Schema: fly.Pointer("reports"), Level: flaps.ManagedPostgresAccessLevelReadWrite},
	}
	accessNotYet := notUpdatedYetError("Access management is not available on this cluster yet")
	serverError := apiAnswer(500, `{"error":"Failed to list access (status 500)"}`)
	const unknownJSON = `[{"name":"analytics","member_count":2,"access":null},{"name":"ops","member_count":0,"access":null}]`

	for _, tt := range []struct {
		name       string
		jsonOutput bool
		err        error    // of the access call for analytics
		wantCalls  []string // ops may be asked about too when that fails
		wantRows   [][]string
		wantJSON   string
		wantErrOut string
	}{
		{
			name:      "access in the table",
			wantCalls: []string{"analytics", "ops"},
			wantRows: [][]string{
				{"NAME", "MEMBERS", "ACCESS"},
				{"analytics", "2", "app (read), billing.reports (read_write)"},
				{"ops", "0", "none"},
			},
		},
		{
			name:       "access in json",
			jsonOutput: true,
			wantCalls:  []string{"analytics", "ops"},
			wantJSON: `[
				{"name":"analytics","member_count":2,"access":[
					{"database":"app","schema":null,"level":"read"},
					{"database":"billing","schema":"reports","level":"read_write"}]},
				{"name":"ops","member_count":0,"access":[]}]`,
		},
		{
			name:       "cluster without access yet",
			err:        accessNotYet,
			wantCalls:  []string{"analytics"},
			wantRows:   [][]string{{"NAME", "MEMBERS", "ACCESS"}, {"analytics", "2", "-"}, {"ops", "0", "-"}},
			wantErrOut: notYet,
		},
		{name: "cluster without access yet, json", jsonOutput: true, err: accessNotYet, wantCalls: []string{"analytics"}, wantJSON: unknownJSON},
		{
			name:       "access call fails",
			err:        serverError,
			wantCalls:  []string{"analytics"},
			wantRows:   [][]string{{"NAME", "MEMBERS", "ACCESS"}, {"analytics", "2", "-"}, {"ops", "0", "-"}},
			wantErrOut: fmt.Sprintf(failed, "-"),
		},
		{name: "access call fails, json", jsonOutput: true, err: serverError, wantCalls: []string{"analytics"}, wantJSON: unknownJSON, wantErrOut: fmt.Sprintf(failed, "null")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stdout, stderr := usersTestContext(t, tt.jsonOutput)
			var mu sync.Mutex
			var calls []string
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				ListManagedPostgresRolesFunc: func(context.Context, string) (flaps.ManagedPostgresRoleList, error) {
					return flaps.ManagedPostgresRoleList{Roles: []flaps.ManagedPostgresRole{{Name: "analytics", MemberCount: 2}, {Name: "ops"}}, RoleCreationEnabled: true}, nil
				},
				ListManagedPostgresAccessFunc: func(ctx context.Context, id, grantee string) ([]flaps.ManagedPostgresAccess, error) {
					assert.Equal(t, "mpg-123", id)
					mu.Lock()
					calls = append(calls, grantee)
					mu.Unlock()
					if grantee == "analytics" {
						return analytics, tt.err
					}
					if tt.err != nil {
						// Ends only when it is told to stop.
						<-ctx.Done()

						return nil, ctx.Err()
					}

					return nil, nil
				},
			})

			require.NoError(t, RunRolesList(ctx, "mpg-123"))
			if tt.err != nil {
				require.Subset(t, calls, tt.wantCalls)
			} else {
				require.ElementsMatch(t, tt.wantCalls, calls)
			}
			require.Equal(t, tt.wantErrOut, stderr.String())
			if tt.wantJSON != "" {
				require.JSONEq(t, tt.wantJSON, stdout.String())
			} else {
				require.Equal(t, tt.wantRows, tableCells(stdout.String()))
			}
		})
	}
}

// Access is looked up for a few roles at a time, and the list keeps its order.
func TestRunRolesListManyRoles(t *testing.T) {
	const count = 100
	roles := make([]flaps.ManagedPostgresRole, count)
	for i := range roles {
		roles[i].Name = fmt.Sprintf("role-%03d", i)
	}

	for _, tt := range []struct {
		name string
		// failing is the role whose lookup fails, if any.
		failing    string
		wantErrOut string
	}{
		{name: "every lookup works"},
		{
			name:    "the first lookup fails",
			failing: "role-000",
			wantErrOut: "Warning: failed to list access for role-000 in cluster mpg-123: boom\n" +
				"The access of the remaining 99 group roles was not checked, so - doesn't mean no access.\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, stdout, stderr := usersTestContext(t, false)
				var mu sync.Mutex
				calls, running, mostRunning := 0, 0, 0
				ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
					ListManagedPostgresRolesFunc: func(context.Context, string) (flaps.ManagedPostgresRoleList, error) {
						return flaps.ManagedPostgresRoleList{Roles: roles, RoleCreationEnabled: true}, nil
					},
					ListManagedPostgresAccessFunc: func(ctx context.Context, _, grantee string) ([]flaps.ManagedPostgresAccess, error) {
						mu.Lock()
						calls++
						running++
						mostRunning = max(mostRunning, running)
						mu.Unlock()
						defer func() {
							mu.Lock()
							running--
							mu.Unlock()
						}()
						if grantee == tt.failing {
							return nil, apiAnswer(500, `{"error":"boom"}`)
						}
						select {
						case <-ctx.Done():
							return nil, ctx.Err()
						case <-time.After(time.Second):
						}

						return []flaps.ManagedPostgresAccess{{Database: "db-" + grantee, Level: flaps.ManagedPostgresAccessLevelRead}}, nil
					},
				})

				start := time.Now()
				require.NoError(t, RunRolesList(ctx, "mpg-123"))
				require.Equal(t, tt.wantErrOut, stderr.String())
				require.LessOrEqual(t, mostRunning, 20)

				wantRows := [][]string{{"NAME", "MEMBERS", "ACCESS"}}
				for _, role := range roles {
					access := "-"
					if tt.failing == "" {
						access = "db-" + role.Name + " (read)"
					}
					wantRows = append(wantRows, []string{role.Name, "0", access})
				}
				require.Equal(t, wantRows, tableCells(stdout.String()))
				if tt.failing == "" {
					require.Equal(t, count, calls)
					require.Less(t, time.Since(start), count*time.Second/2)
				} else {
					require.Less(t, calls, count/2)
					require.Zero(t, time.Since(start))
				}
			})
		})
	}
}

// A cancelled command stops; it isn't a list with unknown access.
func TestRunRolesListCancelled(t *testing.T) {
	ctx, stdout, stderr := usersTestContext(t, false)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		ListManagedPostgresRolesFunc: func(context.Context, string) (flaps.ManagedPostgresRoleList, error) {
			return flaps.ManagedPostgresRoleList{Roles: []flaps.ManagedPostgresRole{{Name: "analytics"}}, RoleCreationEnabled: true}, nil
		},
		ListManagedPostgresAccessFunc: func(context.Context, string, string) ([]flaps.ManagedPostgresAccess, error) {
			cancel()

			return nil, context.Canceled
		},
	})

	require.ErrorIs(t, RunRolesList(ctx, "mpg-123"), context.Canceled)
	require.Empty(t, stdout.String())
	require.Empty(t, stderr.String())
}

func TestRunRolesMembers(t *testing.T) {
	for _, tt := range []struct {
		name       string
		jsonOutput bool
		role       string
		members    []flaps.ManagedPostgresRoleMember
		answers    []error // one per call; the calls after them succeed
		wantCalls  int     // 1 when left out
		wantRows   [][]string
		wantOut    string
		wantJSON   string
		wantErr    string
	}{
		{
			name:     "table, role sent verbatim",
			role:     "Mixed Case/role",
			members:  []flaps.ManagedPostgresRoleMember{{Name: "analyst"}, {Name: "writer"}},
			wantRows: [][]string{{"NAME"}, {"analyst"}, {"writer"}},
		},
		{name: "json", jsonOutput: true, role: "analytics", members: []flaps.ManagedPostgresRoleMember{{Name: "analyst"}}, wantJSON: `[{"name":"analyst"}]`},
		{name: "empty", role: "analytics", members: []flaps.ManagedPostgresRoleMember{}, wantOut: "Group role analytics has no members\n"},
		{name: "empty json", jsonOutput: true, role: "analytics", members: []flaps.ManagedPostgresRoleMember{}, wantJSON: `[]`},
		{
			name:      "waking cluster",
			role:      "analytics",
			members:   []flaps.ManagedPostgresRoleMember{{Name: "analyst"}},
			answers:   []error{apiAnswer(409, wakingBody)},
			wantCalls: 2,
			wantRows:  [][]string{{"NAME"}, {"analyst"}},
		},
		{name: "no such role", role: "analytics", answers: []error{apiAnswer(404, `{"error":"Role not found"}`)}, wantErr: "failed to list members of role analytics in cluster mpg-123: Role not found"},
		{name: "cluster not updated yet", role: "analytics", answers: []error{rolesNotAvailable()}, wantErr: "failed to list members of role analytics in cluster mpg-123: Customer roles are not available on this cluster yet"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stdout, _ := usersTestContext(t, tt.jsonOutput)
			ctx = mpgv2.WithWakeWait(ctx, mpgv2.WakeWait{Timeout: time.Minute, Interval: time.Millisecond})
			require.NoError(t, flag.SetString(ctx, "role", tt.role))
			calls := 0
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{ListManagedPostgresRoleMembersFunc: func(_ context.Context, id, role string) ([]flaps.ManagedPostgresRoleMember, error) {
				calls++
				require.Equal(t, "mpg-123", id)
				require.Equal(t, tt.role, role)
				if calls <= len(tt.answers) {
					return nil, tt.answers[calls-1]
				}

				return tt.members, nil
			}})

			err := RunRolesMembers(ctx, "mpg-123")
			require.Equal(t, max(tt.wantCalls, 1), calls)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				require.Empty(t, flyerr.GetErrorSuggestion(err))
				require.Empty(t, stdout.String())
			} else {
				require.NoError(t, err)
			}
			if tt.wantRows != nil {
				require.Equal(t, tt.wantRows, tableCells(stdout.String()))
			}
			if tt.wantOut != "" {
				require.Equal(t, tt.wantOut, stdout.String())
			}
			if tt.wantJSON != "" {
				require.JSONEq(t, tt.wantJSON, stdout.String())
			}
		})
	}
}
