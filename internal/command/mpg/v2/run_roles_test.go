package cmdv2

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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
				{"NAME", "MEMBERS"},
				{"Team B", "1"},
				{"analytics", "3"},
				{"etl", "0"},
			},
		},
		{name: "json", jsonOutput: true, roles: []flaps.ManagedPostgresRole{{Name: "analytics", MemberCount: 3}}, wantJSON: `[{"name":"analytics","member_count":3}]`},
		{
			name:      "waking cluster",
			roles:     []flaps.ManagedPostgresRole{{Name: "analytics", MemberCount: 3}, {Name: "etl"}},
			answers:   []error{apiAnswer(409, wakingBody)},
			wantCalls: 2,
			wantRows: [][]string{
				{"NAME", "MEMBERS"},
				{"analytics", "3"},
				{"etl", "0"},
			},
			wantErrOut: wakingNotice,
		},
		{
			name:             "creation not available",
			roles:            []flaps.ManagedPostgresRole{{Name: "analytics", MemberCount: 3}},
			creationDisabled: true,
			wantRows:         [][]string{{"NAME", "MEMBERS"}, {"analytics", "3"}},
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
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{ListManagedPostgresRolesFunc: func(_ context.Context, id string) (flaps.ManagedPostgresRoleList, error) {
				calls++
				require.Equal(t, "mpg-123", id)
				if calls <= len(tt.answers) {
					return flaps.ManagedPostgresRoleList{}, tt.answers[calls-1]
				}

				return flaps.ManagedPostgresRoleList{Roles: tt.roles, RoleCreationEnabled: !tt.creationDisabled}, nil
			}})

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
