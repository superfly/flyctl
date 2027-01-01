package cmdv2

import (
	"context"
	"maps"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/mock"
)

const (
	grantCovers = "This covers the tables and sequences that schema_admin owns, including ones it creates later. Those owned by other roles are skipped.\n"
	revokeKeeps = "What it has from group roles, or on tables and sequences that schema_admin doesn't own, isn't removed.\n"
)

const accessNotAvailable = "Access management is not available on this cluster yet"

// accessGrantees are the two kinds of grantee, with the name each test uses.
var accessGrantees = []struct {
	kind GranteeKind
	name string
}{
	{GranteeRole, "analytics"},
	{GranteeUser, "analyst"},
}

func TestRunAccessGrant(t *testing.T) {
	for _, grantee := range accessGrantees {
		name := grantee.name
		what := "failed to give " + name + " access to database app in cluster mpg-123: "
		granted := name + " now has read access to database app in cluster mpg-123\n" + grantCovers

		for _, tt := range []struct {
			name       string
			jsonOutput bool
			flags      map[string]string
			answers    []error
			wantCalls  int // 1 when left out
			wantSchema *string
			wantLevel  flaps.ManagedPostgresAccessLevel
			wantOut    string
			wantJSON   string
			wantErr    string
			wantHint   string
		}{
			{name: "whole database", wantOut: granted},
			{
				name:       "one schema",
				flags:      map[string]string{"schema": "reports", "level": "read_write"},
				wantSchema: fly.Pointer("reports"),
				wantLevel:  flaps.ManagedPostgresAccessLevelReadWrite,
				wantOut:    name + " now has read_write access to schema reports of database app in cluster mpg-123\n" + grantCovers,
			},
			{name: "json", jsonOutput: true, wantJSON: `{"grantee":"` + name + `","database":"app","schema":null,"level":"read"}`},
			{name: "schema not owned by schema_admin", answers: []error{apiAnswer(400, `{"error":"schema \"s\" is not owned by schema_admin"}`)}, wantErr: what + `schema "s" is not owned by schema_admin`},
			{name: "already has the whole database", answers: []error{apiAnswer(400, `{"error":"\"analytics\" already has access to all of database \"app\""}`)}, wantErr: what + `"analytics" already has access to all of database "app"`},
			{
				name:       "no such schema",
				flags:      map[string]string{"schema": "s"},
				answers:    []error{apiAnswer(404, `{"error":"schema \"s\" does not exist in database \"app\""}`)},
				wantSchema: fly.Pointer("s"),
				wantErr:    "failed to give " + name + ` access to schema s of database app in cluster mpg-123: schema "s" does not exist in database "app"`,
			},
			{name: "cluster not updated yet", answers: []error{notUpdatedYetError(accessNotAvailable)}, wantErr: what + accessNotAvailable, wantHint: "Nothing was changed."},
			{name: "waking cluster", answers: []error{apiAnswer(409, wakingBody)}, wantCalls: 2, wantOut: granted},
		} {
			t.Run(string(grantee.kind)+"/"+tt.name, func(t *testing.T) {
				ctx, stdout, _ := manageTestContext(t, tt.jsonOutput)
				ctx = quickWake(ctx)
				setFlags(t, ctx, map[string]string{string(grantee.kind): name, "database": "app", "level": "read"})
				setFlags(t, ctx, tt.flags)
				calls := 0
				client := &mock.FlapsClient{SetManagedPostgresAccessFunc: func(_ context.Context, id string, req flaps.SetManagedPostgresAccessRequest) error {
					calls++
					require.Equal(t, "mpg-123", id)
					level := tt.wantLevel
					if level == "" {
						level = flaps.ManagedPostgresAccessLevelRead
					}
					require.Equal(t, flaps.SetManagedPostgresAccessRequest{Grantee: name, Database: "app", Schema: tt.wantSchema, Level: level}, req)

					return answerNo(tt.answers, calls)
				}}
				// A refused grant to a user looks up its database limit.
				// A role has none, so its cases get no users list.
				if grantee.kind == GranteeUser {
					client.ListManagedPostgresUsersWithSupportFunc = func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
						return flaps.ManagedPostgresUserList{Users: []flaps.ManagedPostgresUser{{Username: name, Role: flaps.ManagedPostgresUserRoleCustom}}}, nil
					}
				}
				ctx = flapsutil.NewContextWithClient(ctx, client)

				err := RunAccessGrant(ctx, "mpg-123", grantee.kind)
				require.Equal(t, max(tt.wantCalls, 1), calls)
				switch {
				case tt.wantErr != "":
					require.EqualError(t, err, tt.wantErr)
					require.Equal(t, tt.wantHint, flyerr.GetErrorSuggestion(err))
					require.Empty(t, stdout.String())
				case tt.wantJSON != "":
					require.NoError(t, err)
					require.JSONEq(t, tt.wantJSON, stdout.String())
				default:
					require.NoError(t, err)
					require.Equal(t, tt.wantOut, stdout.String())
				}
			})
		}
	}
}

// A user limited to databases can't be given access to another one. The
// error names the command that adds it, with the databases it has now, when
// the cluster has that database.
func TestRunAccessGrantRefusedForLimitedUser(t *testing.T) {
	const cantConnect = `user "analyst" can't connect to database "app"; add the database to the user first`
	limited := flaps.ManagedPostgresUser{Username: "analyst", Role: flaps.ManagedPostgresUserRoleCustom, DatabasesLimited: true, Databases: []string{"app1"}}

	for _, tt := range []struct {
		name         string
		body         string
		user         flaps.ManagedPostgresUser
		listErr      error
		databases    []flaps.ManagedPostgresDatabase
		databasesErr error
		wantErr      string
		wantHint     string
	}{
		{
			name:      "limited user",
			body:      `{"error":"user \"analyst\" can't connect to database \"app\"; add the database to the user first"}`,
			user:      limited,
			databases: []flaps.ManagedPostgresDatabase{{Name: "app"}, {Name: "app1"}},
			wantErr:   cantConnect,
			wantHint:  "Add it with: fly mpg users set-databases mpg-123 --username analyst --database app1 --database app",
		},
		{
			name:      "no such database",
			body:      `{"error":"database \"app\" does not exist"}`,
			user:      limited,
			databases: []flaps.ManagedPostgresDatabase{{Name: "app1"}},
			wantErr:   `database "app" does not exist`,
		},
		{
			name:         "the databases list fails",
			body:         `{"error":"another refusal"}`,
			user:         limited,
			databasesErr: apiAnswer(500, `{"error":"boom"}`),
			wantErr:      "another refusal",
		},
		{
			name:    "400 for a user that is not limited",
			body:    `{"error":"another refusal"}`,
			user:    flaps.ManagedPostgresUser{Username: "analyst", Role: flaps.ManagedPostgresUserRoleCustom},
			wantErr: "another refusal",
		},
		{
			name:    "the users list fails",
			body:    `{"error":"another refusal"}`,
			listErr: apiAnswer(500, `{"error":"boom"}`),
			wantErr: "another refusal",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _, _ := manageTestContext(t, false)
			setFlags(t, ctx, map[string]string{"username": "analyst", "database": "app", "level": "read"})
			lists := 0
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				SetManagedPostgresAccessFunc: func(context.Context, string, flaps.SetManagedPostgresAccessRequest) error {
					return apiAnswer(400, tt.body)
				},
				ListManagedPostgresUsersWithSupportFunc: func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
					lists++

					return flaps.ManagedPostgresUserList{Users: []flaps.ManagedPostgresUser{tt.user}}, tt.listErr
				},
				ListManagedPostgresDatabasesFunc: func(context.Context, string) ([]flaps.ManagedPostgresDatabase, error) {
					return tt.databases, tt.databasesErr
				},
			})

			err := RunAccessGrant(ctx, "mpg-123", GranteeUser)
			require.EqualError(t, err, "failed to give analyst access to database app in cluster mpg-123: "+tt.wantErr)
			require.Equal(t, tt.wantHint, flyerr.GetErrorSuggestion(err))
			require.Equal(t, 1, lists)
		})
	}
}

func TestCheckAccessFlags(t *testing.T) {
	all := map[string]string{"database": "app", "level": "read"}
	without := func(name string) map[string]string {
		flags := maps.Clone(all)
		delete(flags, name)

		return flags
	}
	with := func(name, value string) map[string]string {
		flags := maps.Clone(all)
		flags[name] = value

		return flags
	}

	for _, grantee := range accessGrantees {
		kind := string(grantee.kind)
		for _, tt := range []struct {
			name       string
			jsonOutput bool
			noGrantee  bool
			flags      map[string]string
			want       string
		}{
			{name: "all given", flags: all},
			{name: "bad level", flags: with("level", "write"), want: `invalid level "write". Must be one of: read, read_write`},
			{name: "no level", flags: without("level"), want: "level must be specified with --level flag when not running interactively"},
			{name: "no database", flags: without("database"), want: "database must be specified with --database flag when not running interactively"},
			{name: "no database with json", jsonOutput: true, flags: without("database"), want: "database must be specified with --database flag when using --json"},
			{name: "no grantee", noGrantee: true, flags: all, want: kind + " must be specified with --" + kind + " flag when not running interactively"},
			{name: "empty schema", flags: with("schema", ""), want: "--schema can't be empty; leave it out for the whole database"},
			{name: "schema without database", flags: map[string]string{"schema": "reports", "level": "read"}, want: "--schema needs --database"},
		} {
			t.Run(kind+"/"+tt.name, func(t *testing.T) {
				ctx, _, _ := manageTestContext(t, tt.jsonOutput)
				setFlags(t, ctx, tt.flags)
				if !tt.noGrantee {
					setFlags(t, ctx, map[string]string{kind: grantee.name})
				}

				// No client: the check runs before any call.
				err := CheckAccessFlags(ctx, grantee.kind, true)
				if tt.want == "" {
					require.NoError(t, err)
				} else {
					require.EqualError(t, err, tt.want)
				}
			})
		}
	}
}

// revoke has no --level to check or ask for.
func TestCheckAccessFlagsRevoke(t *testing.T) {
	ctx, _, _ := manageTestContext(t, false)
	setFlags(t, ctx, map[string]string{"role": "analytics", "database": "app"})

	require.NoError(t, CheckAccessFlags(ctx, GranteeRole, false))
}

func TestRunAccessRevoke(t *testing.T) {
	for _, grantee := range accessGrantees {
		name := grantee.name
		what := "failed to remove " + name + "'s access to database app in cluster mpg-123: "
		removed := "Removed " + name + "'s access to database app in cluster mpg-123\n" + revokeKeeps

		for _, tt := range []struct {
			name       string
			jsonOutput bool
			noYes      bool
			schema     string
			answers    []error
			wantCalls  int
			wantOut    string
			wantJSON   string
			wantErr    string
			wantTyped  string
		}{
			{name: "whole database with --yes", wantCalls: 1, wantOut: removed},
			{name: "one schema with --yes", schema: "reports", wantCalls: 1, wantOut: "Removed " + name + "'s access to schema reports of database app in cluster mpg-123\n" + revokeKeeps},
			{name: "json", jsonOutput: true, wantCalls: 1, wantJSON: `{"grantee":"` + name + `","database":"app","schema":null}`},
			{name: "refuses without --yes", noYes: true, wantTyped: "--yes flag must be specified when not running interactively"},
			{name: "json refuses without --yes", jsonOutput: true, noYes: true, wantTyped: "--yes flag must be specified when using --json"},
			{name: "has the whole database", answers: []error{apiAnswer(400, `{"error":"\"analytics\" has access to all of database \"app\"; remove that first"}`)}, wantCalls: 1, wantErr: what + `"analytics" has access to all of database "app"; remove that first`},
			{name: "waking cluster", answers: []error{apiAnswer(409, wakingBody)}, wantCalls: 2, wantOut: removed},
		} {
			t.Run(string(grantee.kind)+"/"+tt.name, func(t *testing.T) {
				ctx, stdout, _ := manageTestContext(t, tt.jsonOutput)
				ctx = quickWake(ctx)
				setFlags(t, ctx, map[string]string{string(grantee.kind): name, "database": "app"})
				var wantSchema *string
				if tt.schema != "" {
					setFlags(t, ctx, map[string]string{"schema": tt.schema})
					wantSchema = &tt.schema
				}
				if !tt.noYes {
					setFlags(t, ctx, map[string]string{"yes": "true"})
				}
				calls := 0
				ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{RemoveManagedPostgresAccessFunc: func(_ context.Context, id, gotGrantee, database string, schema *string) error {
					calls++
					require.Equal(t, "mpg-123", id)
					require.Equal(t, name, gotGrantee)
					require.Equal(t, "app", database)
					require.Equal(t, wantSchema, schema)

					return answerNo(tt.answers, calls)
				}})

				err := RunAccessRevoke(ctx, "mpg-123", grantee.kind)
				require.Equal(t, tt.wantCalls, calls)
				switch {
				case tt.wantTyped != "":
					requireTypedError(t, err, tt.wantTyped)
					require.Empty(t, stdout.String())
				case tt.wantErr != "":
					require.EqualError(t, err, tt.wantErr)
					require.Empty(t, flyerr.GetErrorSuggestion(err))
					require.Empty(t, stdout.String())
				case tt.wantJSON != "":
					require.NoError(t, err)
					require.JSONEq(t, tt.wantJSON, stdout.String())
				default:
					require.NoError(t, err)
					require.Equal(t, tt.wantOut, stdout.String())
				}
			})
		}
	}
}

func TestAccessCell(t *testing.T) {
	read, readWrite := "read", "read_write"
	whole := accessJSON{Database: "app", Level: &read}
	oneSchema := accessJSON{Database: "app", Schema: fly.Pointer("reports"), Level: &readWrite}
	unknownLevel := accessJSON{Database: "billing"}

	for _, tt := range []struct {
		name   string
		access []accessJSON
		want   string
	}{
		{name: "none", access: []accessJSON{}, want: "none"},
		{name: "whole database", access: []accessJSON{whole}, want: "app (read)"},
		{name: "one schema", access: []accessJSON{oneSchema}, want: "app.reports (read_write)"},
		{name: "unknown level", access: []accessJSON{unknownLevel}, want: "billing (unknown)"},
		{name: "three entries", access: []accessJSON{whole, oneSchema, unknownLevel}, want: "app (read), app.reports (read_write), billing (unknown)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, accessCell(tt.access))
		})
	}
}

// listAccess keeps the API's shape: null for a level fly-go doesn't know, and
// a list, not null, when there is nothing.
func TestListAccess(t *testing.T) {
	ctx, _, _ := manageTestContext(t, false)
	answer := []flaps.ManagedPostgresAccess{{Database: "app", Level: flaps.ManagedPostgresAccessLevelRead}, {Database: "billing", Schema: fly.Pointer("reports")}}
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{ListManagedPostgresAccessFunc: func(_ context.Context, id, grantee string) ([]flaps.ManagedPostgresAccess, error) {
		require.Equal(t, "mpg-123", id)
		if grantee == "nobody" {
			return nil, nil
		}

		return answer, nil
	}})

	access, err := listAccess(ctx, "mpg-123", "analytics")
	require.NoError(t, err)
	require.Equal(t, []accessJSON{{Database: "app", Level: fly.Pointer("read")}, {Database: "billing", Schema: fly.Pointer("reports")}}, access)

	access, err = listAccess(ctx, "mpg-123", "nobody")
	require.NoError(t, err)
	require.Equal(t, []accessJSON{}, access)
}
