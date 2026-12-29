package cmdv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/mock"
	mpgv2 "github.com/superfly/flyctl/internal/uiex/mpg/v2"
	"github.com/superfly/flyctl/iostreams"
)

// usersTestContext builds a context that mirrors the shape used by the mpg/v2
// command package: a flag set for the user/role/yes flags, an iostreams pair
// for table/JSON output, and the JSON output toggle carried on the config.
func usersTestContext(t *testing.T, jsonOutput bool) (context.Context, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()

	io, _, stdout, stderr := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), io)
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: jsonOutput})
	flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
	flags.String("username", "", "")
	flags.String("role", "", "")
	flags.Bool("yes", false, "")
	flags.Bool("kill-sessions", false, "")
	flags.StringArray("database", nil, "")
	flags.Bool("all-databases", false, "")

	return flagctx.NewContext(ctx, flags), stdout, stderr
}

func wrappedNotFound() error {
	return fmt.Errorf("public users: %w", &flaps.FlapsError{
		ResponseStatusCode: 404,
		OriginalError:      errors.New("not found"),
	})
}

// tableCells splits a rendered table into trimmed cells, one row per line,
// header first. A one-column table has no separators, so each non-empty line
// is a row.
func tableCells(out string) [][]string {
	var rows [][]string
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		cells := strings.Split(line, "│")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		rows = append(rows, cells)
	}

	return rows
}

func TestRunUsersList(t *testing.T) {
	const rolesNote = "This cluster doesn't report group roles yet."
	appRead := []flaps.ManagedPostgresAccess{{Database: "app", Level: flaps.ManagedPostgresAccessLevelRead}}
	writerAndAnalyst := []flaps.ManagedPostgresUser{
		{Username: "app_user", Role: flaps.ManagedPostgresUserRoleWriter, Roles: []string{}},
		{Username: "analyst", Role: flaps.ManagedPostgresUserRoleCustom, Roles: []string{}},
	}
	threeCustom := []flaps.ManagedPostgresUser{
		{Username: "analyst", Role: flaps.ManagedPostgresUserRoleCustom, Roles: []string{}},
		{Username: "builder", Role: flaps.ManagedPostgresUserRoleCustom, Roles: []string{}},
		{Username: "carol", Role: flaps.ManagedPostgresUserRoleCustom, Roles: []string{}},
	}
	threeCustomRows := func(analyst, builder, carol string) [][]string {
		return [][]string{
			{"NAME", "ROLE", "ROLES", "DATABASES", "ACCESS"},
			{"analyst", "custom", "-", "all", analyst},
			{"builder", "custom", "-", "all", builder},
			{"carol", "custom", "-", "all", carol},
		}
	}
	threeCustomJSON := func(analyst, builder, carol string) string {
		return fmt.Sprintf(`[
			{"name":"analyst","role":"custom","roles":[],"databases_limited":false,"databases":[],"access":%s},
			{"name":"builder","role":"custom","roles":[],"databases_limited":false,"databases":[],"access":%s},
			{"name":"carol","role":"custom","roles":[],"databases_limited":false,"databases":[],"access":%s}
		]`, analyst, builder, carol)
	}
	noAnalyst := apiAnswer(404, `{"error":"\"analyst\" does not exist"}`)
	const noAnalystWarning = `Warning: failed to list access for analyst in cluster mpg-123: "analyst" does not exist`
	tests := []struct {
		name         string
		jsonOutput   bool
		publicUsers  []flaps.ManagedPostgresUser
		publicErr    error
		legacyUsers  []mpgv2.User
		legacyErr    error
		wantLegacy   bool
		wantErr      string
		wantContains []string
		wantRows     [][]string
		wantJSON     string
		wantStderr   string
		// access is what each grantee was given, and accessErrs the answers
		// that are errors. wantAccess is who was asked about. With stops, the
		// lookups under way end only when they are told to, and wantAccess is
		// who is always asked about.
		access     map[string][]flaps.ManagedPostgresAccess
		accessErrs map[string]error
		stops      bool
		wantAccess []string
	}{
		{name: "public table", publicUsers: []flaps.ManagedPostgresUser{{Username: "app_user", Role: flaps.ManagedPostgresUserRoleWriter}}, wantContains: []string{"NAME", "ROLE", "app_user", "writer"}, wantStderr: rolesNote},
		{
			name: "roles and databases cells",
			publicUsers: []flaps.ManagedPostgresUser{
				{Username: "analyst", Role: flaps.ManagedPostgresUserRoleCustom, Roles: []string{"Team B", "analytics"}, DatabasesLimited: true, Databases: []string{"app1", "app2"}},
				{Username: "app_user", Role: flaps.ManagedPostgresUserRoleWriter, Roles: []string{}},
				{Username: "dropped", Role: flaps.ManagedPostgresUserRoleCustom, Roles: []string{}, DatabasesLimited: true},
				{Username: "open_custom", Role: flaps.ManagedPostgresUserRoleCustom, Roles: []string{}},
				{Username: "sql_login", Roles: []string{"analytics"}},
			},
			access:     map[string][]flaps.ManagedPostgresAccess{"analyst": appRead},
			wantAccess: []string{"analyst", "dropped", "open_custom"},
			wantRows: [][]string{
				{"NAME", "ROLE", "ROLES", "DATABASES", "ACCESS"},
				{"analyst", "custom", "Team B, analytics", "app1, app2", "app (read)"},
				{"app_user", "writer", "-", "all", "-"},
				{"dropped", "custom", "-", "none", "none"},
				{"open_custom", "custom", "-", "all", "none"},
				{"sql_login", "-", "analytics", "unknown", "-"},
			},
		},
		{
			name:        "roles not reported are blank",
			publicUsers: []flaps.ManagedPostgresUser{{Username: "fly-user", Role: flaps.ManagedPostgresUserRoleSchemaAdmin}},
			wantRows: [][]string{
				{"NAME", "ROLE", "ROLES", "DATABASES", "ACCESS"},
				{"fly-user", "schema_admin", "", "all", "-"},
			},
			wantStderr: rolesNote,
		},
		{
			name:       "public JSON keeps legacy name shape",
			jsonOutput: true,
			publicUsers: []flaps.ManagedPostgresUser{
				{Username: "analyst", Role: flaps.ManagedPostgresUserRoleCustom, Roles: []string{"analytics"}, DatabasesLimited: true, Databases: []string{"app1"}},
				{Username: "app_user", Role: flaps.ManagedPostgresUserRoleReader, Roles: []string{}},
				{Username: "old", Role: flaps.ManagedPostgresUserRoleWriter},
				{Username: "locked_out", Role: flaps.ManagedPostgresUserRoleCustom, Roles: []string{}, DatabasesLimited: true},
				{Username: "sql_login", Roles: []string{"analytics"}},
			},
			access:     map[string][]flaps.ManagedPostgresAccess{"analyst": appRead},
			wantAccess: []string{"analyst", "locked_out"},
			wantJSON: `[
				{"name":"analyst","role":"custom","roles":["analytics"],"databases_limited":true,"databases":["app1"],"access":[{"database":"app","schema":null,"level":"read"}]},
				{"name":"app_user","role":"reader","roles":[],"databases_limited":false,"databases":[],"access":null},
				{"name":"old","role":"writer","roles":null,"databases_limited":false,"databases":[],"access":null},
				{"name":"locked_out","role":"custom","roles":[],"databases_limited":true,"databases":[],"access":[]},
				{"name":"sql_login","role":"","roles":["analytics"],"databases_limited":false,"databases":[],"access":null}
			]`,
		},
		{name: "public empty", wantContains: []string{"No users found for cluster mpg-123"}},
		{name: "public empty JSON", jsonOutput: true, wantJSON: `[]`},
		{name: "wrapped 404 fallback", publicErr: wrappedNotFound(), legacyUsers: []mpgv2.User{{Name: "legacy_user", Role: "schema_admin"}}, wantLegacy: true, wantContains: []string{"legacy_user", "schema_admin"}, wantStderr: rolesNote},
		{
			name:        "access for custom users only",
			publicUsers: writerAndAnalyst,
			access:      map[string][]flaps.ManagedPostgresAccess{"analyst": appRead},
			wantAccess:  []string{"analyst"},
			wantRows: [][]string{
				{"NAME", "ROLE", "ROLES", "DATABASES", "ACCESS"},
				{"app_user", "writer", "-", "all", "-"},
				{"analyst", "custom", "-", "all", "app (read)"},
			},
		},
		{
			name:        "access in json",
			jsonOutput:  true,
			publicUsers: writerAndAnalyst,
			access:      map[string][]flaps.ManagedPostgresAccess{"analyst": appRead},
			wantAccess:  []string{"analyst"},
			wantJSON: `[
				{"name":"app_user","role":"writer","roles":[],"databases_limited":false,"databases":[],"access":null},
				{"name":"analyst","role":"custom","roles":[],"databases_limited":false,"databases":[],"access":[{"database":"app","schema":null,"level":"read"}]}
			]`,
		},
		{
			name:        "cluster without access yet",
			publicUsers: threeCustom,
			accessErrs:  map[string]error{"analyst": notUpdatedYetError(accessNotAvailable)},
			stops:       true,
			wantAccess:  []string{"analyst"},
			wantRows:    threeCustomRows("-", "-", "-"),
			wantStderr:  "This cluster doesn't report access yet.",
		},
		{
			name:        "a user deleted since the list was read",
			publicUsers: threeCustom,
			access:      map[string][]flaps.ManagedPostgresAccess{"builder": appRead},
			accessErrs:  map[string]error{"analyst": noAnalyst},
			wantAccess:  []string{"analyst", "builder", "carol"},
			wantRows:    threeCustomRows("-", "app (read)", "none"),
			wantStderr:  noAnalystWarning,
		},
		{
			name:        "a user deleted since the list was read, json",
			jsonOutput:  true,
			publicUsers: threeCustom,
			access:      map[string][]flaps.ManagedPostgresAccess{"builder": appRead},
			accessErrs:  map[string]error{"analyst": noAnalyst},
			wantAccess:  []string{"analyst", "builder", "carol"},
			wantJSON:    threeCustomJSON("null", `[{"database":"app","schema":null,"level":"read"}]`, "[]"),
			wantStderr:  noAnalystWarning,
		},
		{
			name:        "access call fails",
			publicUsers: threeCustom,
			accessErrs:  map[string]error{"analyst": apiAnswer(500, `{"error":"boom"}`)},
			stops:       true,
			wantAccess:  []string{"analyst"},
			wantRows:    threeCustomRows("-", "-", "-"),
			wantStderr: "Warning: failed to list access for analyst in cluster mpg-123: boom\n" +
				"The access of the remaining 2 custom users was not checked, so - doesn't mean no access.",
		},
		{
			name:        "access call fails, json",
			jsonOutput:  true,
			publicUsers: threeCustom,
			accessErrs:  map[string]error{"analyst": apiAnswer(500, `{"error":"boom"}`)},
			stops:       true,
			wantAccess:  []string{"analyst"},
			wantJSON:    threeCustomJSON("null", "null", "null"),
			wantStderr: "Warning: failed to list access for analyst in cluster mpg-123: boom\n" +
				"The access of the remaining 2 custom users was not checked, so null doesn't mean no access.",
		},
		{
			name:        "the 404 is about the cluster",
			publicUsers: threeCustom,
			accessErrs:  map[string]error{"analyst": apiAnswer(404, clusterNotFoundBody)},
			stops:       true,
			wantAccess:  []string{"analyst"},
			wantRows:    threeCustomRows("-", "-", "-"),
			wantStderr: "Warning: failed to list access for analyst in cluster mpg-123: the cluster was not found, or your token doesn't have access to do this\n" +
				"The access of the remaining 2 custom users was not checked, so - doesn't mean no access.",
		},
		{
			name:        "the last access call fails",
			publicUsers: threeCustom[:1],
			accessErrs:  map[string]error{"analyst": apiAnswer(500, `{"error":"boom"}`)},
			stops:       true,
			wantAccess:  []string{"analyst"},
			wantRows:    threeCustomRows("-", "-", "-")[:2],
			wantStderr:  "Warning: failed to list access for analyst in cluster mpg-123: boom",
		},
		{
			name:        "list from the older API",
			publicErr:   wrappedNotFound(),
			legacyUsers: []mpgv2.User{{Name: "analyst", Role: "custom", Roles: []string{}, DatabasesLimited: true, Databases: []string{"app1"}}},
			wantLegacy:  true,
			wantRows: [][]string{
				{"NAME", "ROLE", "ROLES", "DATABASES", "ACCESS"},
				{"analyst", "custom", "-", "app1", "-"},
			},
		},
		{name: "non-404 authoritative", publicErr: &flaps.FlapsError{ResponseStatusCode: 422, OriginalError: errors.New("invalid")}, wantErr: "failed to list users for cluster mpg-123", wantLegacy: false},
		{name: "legacy failure", publicErr: flaps.ErrFlapsNotFound, legacyErr: errors.New("legacy boom"), wantLegacy: true, wantErr: "failed to list users for cluster mpg-123: legacy boom"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stdout, stderr := usersTestContext(t, tt.jsonOutput)
			publicCalls, legacyCalls := 0, 0
			var mu sync.Mutex
			var accessCalls []string
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				ListManagedPostgresUsersWithSupportFunc: func(_ context.Context, id string) (flaps.ManagedPostgresUserList, error) {
					publicCalls++
					require.Equal(t, "mpg-123", id)

					return flaps.ManagedPostgresUserList{Users: tt.publicUsers}, tt.publicErr
				},
				ListManagedPostgresAccessFunc: func(ctx context.Context, id, grantee string) ([]flaps.ManagedPostgresAccess, error) {
					assert.Equal(t, "mpg-123", id)
					mu.Lock()
					accessCalls = append(accessCalls, grantee)
					mu.Unlock()
					if tt.stops && tt.accessErrs[grantee] == nil {
						<-ctx.Done()

						return nil, ctx.Err()
					}

					return tt.access[grantee], tt.accessErrs[grantee]
				},
			})
			ctx = mpgv2.NewContextWithClient(ctx, &mock.MpgV2Client{ListUsersFunc: func(_ context.Context, id string) (mpgv2.ListUsersResponse, error) {
				legacyCalls++
				require.Equal(t, "mpg-123", id)

				return mpgv2.ListUsersResponse{Data: tt.legacyUsers}, tt.legacyErr
			}})

			err := RunUsersList(ctx, "mpg-123")
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, 1, publicCalls)
			require.Equal(t, tt.wantLegacy, legacyCalls == 1)
			if tt.stops {
				require.Subset(t, accessCalls, tt.wantAccess)
			} else {
				require.ElementsMatch(t, tt.wantAccess, accessCalls)
			}
			for _, want := range tt.wantContains {
				require.Contains(t, stdout.String(), want)
			}
			if tt.wantRows != nil {
				require.Equal(t, tt.wantRows, tableCells(stdout.String()))
			}
			if tt.wantJSON != "" {
				var got, want any
				require.NoError(t, json.Unmarshal(stdout.Bytes(), &got))
				require.NoError(t, json.Unmarshal([]byte(tt.wantJSON), &want))
				require.Equal(t, want, got)
				require.NotContains(t, stdout.String(), "username")
			}
			if tt.wantStderr != "" {
				require.Equal(t, tt.wantStderr+"\n", stderr.String())
			} else {
				require.Empty(t, stderr.String())
			}
			require.NotContains(t, strings.ToLower(stdout.String()), "password")
			require.NotContains(t, strings.ToLower(stdout.String()), "credential")
		})
	}
}

func TestListUsersWithSupport(t *testing.T) {
	publicUser := flaps.ManagedPostgresUser{Username: "analyst", Role: flaps.ManagedPostgresUserRoleCustom, Roles: []string{}}
	public := []mpgv2.User{{Name: "analyst", Role: "custom", Roles: []string{}}}
	legacy := []mpgv2.User{{Name: "legacy_user", Role: "writer"}}

	for _, tt := range []struct {
		name       string
		answers    []error // one per public call; the calls after them succeed
		want       usersList
		wantErr    string
		wantPublic int
		wantLegacy int
	}{
		{name: "public list", want: usersList{Users: public, CustomUsersSupported: true}, wantPublic: 1},
		{name: "waking cluster", answers: []error{apiAnswer(409, wakingBody)}, want: usersList{Users: public, CustomUsersSupported: true}, wantPublic: 2},
		{name: "no route", answers: []error{apiAnswer(404, "")}, want: usersList{Users: legacy, Legacy: true}, wantPublic: 1, wantLegacy: 1},
		{name: "the API's own 404", answers: []error{apiAnswer(404, `{"error":"User not found"}`)}, wantErr: "User not found", wantPublic: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _, _ := usersTestContext(t, false)
			ctx = mpgv2.WithWakeWait(ctx, mpgv2.WakeWait{Timeout: time.Minute, Interval: time.Millisecond})
			publicCalls, legacyCalls := 0, 0
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{ListManagedPostgresUsersWithSupportFunc: func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
				publicCalls++
				if publicCalls <= len(tt.answers) {
					return flaps.ManagedPostgresUserList{}, tt.answers[publicCalls-1]
				}

				return flaps.ManagedPostgresUserList{Users: []flaps.ManagedPostgresUser{publicUser}, CustomUsersSupported: true}, nil
			}})
			ctx = mpgv2.NewContextWithClient(ctx, &mock.MpgV2Client{ListUsersFunc: func(context.Context, string) (mpgv2.ListUsersResponse, error) {
				legacyCalls++

				return mpgv2.ListUsersResponse{Data: legacy}, nil
			}})

			got, err := listUsersWithSupport(ctx, "mpg-123")
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.want, got)
			require.Equal(t, tt.wantPublic, publicCalls)
			require.Equal(t, tt.wantLegacy, legacyCalls)
		})
	}
}

// clusterNotFoundBody is the API's answer for an unknown cluster and for a
// token without write access.
const clusterNotFoundBody = `{"error":"Cluster not found"}`

// customNotAvailable is the API's text for a cluster that can't have custom
// users or database limits yet.
const customNotAvailable = "Custom users and database limits are not available on this cluster yet"

// notUpdatedYetError is the API's answer for a cluster that can't do this yet.
func notUpdatedYetError(text string) error {
	return apiAnswer(422, fmt.Sprintf(`{"error":%q,"status":"maintenance_required"}`, text))
}

// requireNotChanged checks that err carries the API's text for a cluster that
// isn't updated yet, and says nothing was changed.
func requireNotChanged(t *testing.T, err error, text string) {
	t.Helper()
	require.ErrorContains(t, err, text)
	require.NotContains(t, err.Error(), "may have been created")
	require.Equal(t, "Nothing was changed.", flyerr.GetErrorSuggestion(err))
}

func setDatabases(t *testing.T, ctx context.Context, databases ...string) {
	t.Helper()
	for _, database := range databases {
		require.NoError(t, flag.FromContext(ctx).Set("database", database))
	}
}

func TestRunUsersCreateRoutingAndValidation(t *testing.T) {
	tests := []struct {
		name           string
		username       string
		role           string
		databases      []string
		wantDatabases  []string // the request's, when not databases itself
		publicErr      error
		legacyErr      error
		wantPublic     bool
		wantLegacy     bool
		wantErr        string
		wantNotChanged string
		wantSuggestion string
		wantErrMissing string
		wantContains   []string
		wantMissing    []string
	}{
		{name: "public success", username: "new_user", role: "writer", wantPublic: true, wantContains: []string{"Databases: all"}, wantMissing: []string{"until they get access"}},
		{name: "custom accepted with every database", username: "analyst", role: "custom", wantPublic: true, wantContains: []string{"Role: custom", "Databases: all", "custom users can't read or write anything until they get access. Give it with:\n  fly mpg users grant mpg-123 --username analyst --database <database> --level read\n"}},
		{name: "custom limited to databases", username: "analyst", role: "custom", databases: []string{"app1", "app2"}, wantPublic: true, wantContains: []string{"Databases: app1, app2", "fly mpg users grant mpg-123 --username analyst --database <database> --level read"}},
		{name: "databases sorted and sent once", username: "analyst", role: "custom", databases: []string{"b", "a", "b"}, wantDatabases: []string{"a", "b"}, wantPublic: true, wantContains: []string{"Databases: a, b"}},
		{name: "--role given: no support check", username: "x", role: "custom", wantPublic: true},
		{name: "database without role means custom", username: "analyst", databases: []string{"app1"}, wantPublic: true, wantContains: []string{"Using role custom", "Role: custom", "Databases: app1"}},
		{name: "404 with databases does not fall back", username: "analyst", role: "custom", databases: []string{"app1"}, publicErr: wrappedNotFound(), wantPublic: true, wantErr: "failed to create user: limiting a user to databases isn't available yet", wantSuggestion: "Leave out --database to give the user every database, or try again later."},
		{name: "token without write access, with databases", username: "analyst", role: "custom", databases: []string{"app1"}, publicErr: apiAnswer(404, clusterNotFoundBody), wantPublic: true, wantErr: "failed to create user: the cluster was not found, or your token doesn't have access to do this", wantErrMissing: "isn't available yet"},
		{name: "token without write access", username: "new_user", role: "writer", publicErr: apiAnswer(404, clusterNotFoundBody), legacyErr: errors.New("legacy boom"), wantPublic: true, wantLegacy: true, wantErr: "legacy boom", wantSuggestion: "Your token may not have write access to this cluster."},
		{name: "wrapped 404 fallback", username: "new_user", role: "reader", publicErr: wrappedNotFound(), wantPublic: true, wantLegacy: true},
		{name: "custom 404 without databases falls back", username: "analyst", role: "custom", publicErr: wrappedNotFound(), wantPublic: true, wantLegacy: true},
		{name: "cluster not updated yet", username: "analyst", role: "custom", databases: []string{"app1"}, publicErr: notUpdatedYetError(customNotAvailable), wantPublic: true, wantErr: "failed to create user", wantNotChanged: customNotAvailable},
		{name: "conflict authoritative", username: "new_user", role: "writer", publicErr: &flaps.FlapsError{ResponseStatusCode: 409, OriginalError: errors.New("exists")}, wantPublic: true, wantErr: "failed to create user"},
		{name: "username required first", role: "writer", wantErr: "username must be specified"},
		{name: "role required", username: "new_user", wantErr: "user role must be specified"},
		{name: "role validated before API", username: "new_user", role: "owner", wantErr: `invalid role "owner". Must be one of: schema_admin, writer, reader, custom`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stdout, _ := usersTestContext(t, false)
			if tt.username != "" {
				require.NoError(t, flag.SetString(ctx, "username", tt.username))
			}
			if tt.role != "" {
				require.NoError(t, flag.SetString(ctx, "role", tt.role))
			}
			setDatabases(t, ctx, tt.databases...)
			publicCalls, legacyCalls := 0, 0
			// With the role on the command line, or no terminal to ask in,
			// nothing needs the users list.
			list := func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
				t.Error("users listed")

				return flaps.ManagedPostgresUserList{}, nil
			}
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{ListManagedPostgresUsersWithSupportFunc: list, CreateManagedPostgresUserFunc: func(_ context.Context, id string, req flaps.CreateManagedPostgresUserRequest) (flaps.ManagedPostgresUser, error) {
				publicCalls++
				require.Equal(t, "mpg-123", id)
				// nil, never an empty list, when no database was named.
				wantRole := tt.role
				if wantRole == "" {
					wantRole = "custom"
				}
				wantDatabases := tt.databases
				if tt.wantDatabases != nil {
					wantDatabases = tt.wantDatabases
				}
				require.Equal(t, flaps.CreateManagedPostgresUserRequest{Username: tt.username, Role: wantRole, Databases: wantDatabases}, req)

				return flaps.ManagedPostgresUser{
					Username:         tt.username,
					Role:             flaps.ManagedPostgresUserRole(req.Role),
					Roles:            []string{},
					DatabasesLimited: len(req.Databases) > 0,
					Databases:        req.Databases,
				}, tt.publicErr
			}})
			ctx = mpgv2.NewContextWithClient(ctx, &mock.MpgV2Client{CreateUserWithRoleFunc: func(_ context.Context, id string, input mpgv2.CreateUserWithRoleInput) (mpgv2.CreateUserWithRoleResponse, error) {
				legacyCalls++
				require.Equal(t, mpgv2.CreateUserWithRoleInput{Username: tt.username, Role: tt.role}, input)

				return mpgv2.CreateUserWithRoleResponse{Data: mpgv2.User{Name: tt.username, Role: tt.role}}, tt.legacyErr
			}})
			err := RunUsersCreate(ctx, "mpg-123")
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.NotContains(t, stdout.String(), "User created successfully!")
			} else {
				require.NoError(t, err)
				require.Contains(t, stdout.String(), "User created successfully!")
			}
			switch {
			case tt.wantNotChanged != "":
				requireNotChanged(t, err, tt.wantNotChanged)
			case tt.wantSuggestion != "":
				require.Equal(t, tt.wantSuggestion, flyerr.GetErrorSuggestion(err))
			default:
				require.Empty(t, flyerr.GetErrorSuggestion(err))
			}
			if tt.wantErrMissing != "" {
				require.NotContains(t, err.Error(), tt.wantErrMissing)
			}
			for _, want := range tt.wantContains {
				require.Contains(t, stdout.String(), want)
			}
			for _, missing := range tt.wantMissing {
				require.NotContains(t, stdout.String(), missing)
			}
			require.Equal(t, tt.wantPublic, publicCalls == 1)
			require.Equal(t, tt.wantLegacy, legacyCalls == 1)
		})
	}
}

func TestRunUsersSetRoleRouting(t *testing.T) {
	for _, tt := range []struct {
		name           string
		role           string
		wakingFirst    bool // the cluster is waking on the first call
		publicErr      error
		legacyErr      error
		wantLegacy     bool
		wantErr        string
		wantExactErr   string
		wantNotChanged string
		wantSuggestion string
	}{
		{name: "public success"},
		{name: "custom reaches the public API", role: "custom"},
		{name: "custom reaches the fallback", role: "custom", publicErr: wrappedNotFound(), wantLegacy: true},
		{name: "wrapped 404 fallback", publicErr: wrappedNotFound(), wantLegacy: true},
		{name: "wrapped 404 legacy failure", publicErr: wrappedNotFound(), legacyErr: errors.New("legacy update boom"), wantLegacy: true, wantExactErr: "failed to update user role: legacy update boom"},
		{name: "server error authoritative", publicErr: &flaps.FlapsError{ResponseStatusCode: 500, OriginalError: errors.New("boom")}, wantErr: "failed to update user role"},
		{name: "cluster not updated yet", role: "custom", publicErr: notUpdatedYetError(customNotAvailable), wantErr: "failed to update user role", wantNotChanged: customNotAvailable},
		{name: "missing user is the API's answer", publicErr: apiAnswer(404, `{"error":"User not found"}`), wantErr: "User not found"},
		{name: "token without write access", publicErr: apiAnswer(404, clusterNotFoundBody), legacyErr: errors.New("legacy boom"), wantLegacy: true, wantExactErr: "failed to update user role: legacy boom", wantSuggestion: "Your token may not have write access to this cluster."},
		{name: "one prefix only", role: "custom", publicErr: fmt.Errorf("failed to update Managed Postgres user role: %w", apiAnswer(400, `{"error":"another refusal"}`)), wantExactErr: "failed to update user role: another refusal"},
		{name: "waking cluster", wakingFirst: true},
		{name: "change did not finish", publicErr: apiAnswer(500, `{"error":"the backend's text"}`), wantErr: "the backend's text"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			role := tt.role
			if role == "" {
				role = "reader"
			}
			ctx, stdout, _ := usersTestContext(t, false)
			require.NoError(t, flag.SetString(ctx, "username", "app_user"))
			require.NoError(t, flag.SetString(ctx, "role", role))
			// Only routing here; the custom confirmation has its own test.
			require.NoError(t, flag.FromContext(ctx).Set("yes", "true"))
			ctx = mpgv2.WithWakeWait(ctx, mpgv2.WakeWait{Timeout: time.Minute, Interval: time.Millisecond})
			publicCalls, legacyCalls := 0, 0
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{UpdateManagedPostgresUserRoleFunc: func(_ context.Context, id, username string, req flaps.UpdateManagedPostgresUserRoleRequest) error {
				publicCalls++
				require.Equal(t, "mpg-123", id)
				require.Equal(t, "app_user", username)
				require.Equal(t, role, req.Role)
				if tt.wakingFirst && publicCalls == 1 {
					return apiAnswer(409, wakingBody)
				}

				return tt.publicErr
			}})
			ctx = mpgv2.NewContextWithClient(ctx, &mock.MpgV2Client{UpdateUserRoleFunc: func(_ context.Context, id, username string, input mpgv2.UpdateUserRoleInput) error {
				legacyCalls++
				require.Equal(t, role, input.Role)

				return tt.legacyErr
			}})
			err := RunUsersSetRole(ctx, "mpg-123")
			if tt.wantExactErr != "" {
				require.EqualError(t, err, tt.wantExactErr)
				require.NotContains(t, stdout.String(), "User role updated successfully!")
			} else if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
				require.Contains(t, stdout.String(), "User role updated successfully!")
			}
			if tt.wantNotChanged != "" {
				requireNotChanged(t, err, tt.wantNotChanged)
			} else {
				require.Equal(t, tt.wantSuggestion, flyerr.GetErrorSuggestion(err))
			}
			if tt.wakingFirst {
				require.Equal(t, 2, publicCalls)
			} else {
				require.Equal(t, 1, publicCalls)
			}
			require.Equal(t, tt.wantLegacy, legacyCalls == 1)
		})
	}
}

// The API's refusal of a limited user, or of one with access, doesn't name
// the command to run first, so set-role looks the user up and adds it.
func TestRunUsersSetRoleLimitedUser(t *testing.T) {
	const limited = `{"error":"user \"analyst\" is limited to databases; give it every database before changing its role"}`
	const hasAccess = `{"error":"user \"analyst\" has access to data; remove its access before changing its role"}`
	const hasAccessErr = `failed to update user role: user "analyst" has access to data; remove its access before changing its role`
	custom := flaps.ManagedPostgresUser{Username: "analyst", Role: flaps.ManagedPostgresUserRoleCustom}
	for _, tt := range []struct {
		name           string
		body           string
		user           flaps.ManagedPostgresUser
		access         []flaps.ManagedPostgresAccess
		accessErr      error
		olderAPI       bool // the users list comes from the older API
		wantErr        string
		wantSuggestion string
		wantAccess     int
	}{
		{
			name:           "limited user from --username",
			body:           limited,
			user:           flaps.ManagedPostgresUser{Username: "analyst", Role: flaps.ManagedPostgresUserRoleCustom, DatabasesLimited: true, Databases: []string{"app1"}},
			wantErr:        `failed to update user role: user "analyst" is limited to databases; give it every database before changing its role`,
			wantSuggestion: "Give it every database first: fly mpg users set-databases mpg-123 --username analyst --all-databases",
		},
		{
			name:    "400 for a user that is not limited",
			body:    `{"error":"another refusal"}`,
			user:    flaps.ManagedPostgresUser{Username: "analyst", Role: flaps.ManagedPostgresUserRoleWriter},
			wantErr: "failed to update user role: another refusal",
		},
		{
			name:           "custom user with access",
			body:           hasAccess,
			user:           custom,
			access:         []flaps.ManagedPostgresAccess{{Database: "app", Level: flaps.ManagedPostgresAccessLevelRead}},
			wantErr:        hasAccessErr,
			wantSuggestion: "Remove its access first with fly mpg users revoke. It has: app (read)",
			wantAccess:     1,
		},
		{name: "custom user without access", body: hasAccess, user: custom, wantErr: hasAccessErr, wantAccess: 1},
		{name: "custom user whose access can't be listed", body: hasAccess, user: custom, accessErr: apiAnswer(500, `{"error":"boom"}`), wantErr: hasAccessErr, wantAccess: 1},
		{name: "custom user listed by the older API", body: hasAccess, user: custom, olderAPI: true, wantErr: hasAccessErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _, _ := usersTestContext(t, false)
			require.NoError(t, flag.SetString(ctx, "username", "analyst"))
			require.NoError(t, flag.SetString(ctx, "role", "reader"))
			lists, accessCalls := 0, 0
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				ListManagedPostgresUsersWithSupportFunc: func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
					lists++
					if tt.olderAPI {
						return flaps.ManagedPostgresUserList{}, wrappedNotFound()
					}

					return flaps.ManagedPostgresUserList{Users: []flaps.ManagedPostgresUser{tt.user}}, nil
				},
				ListManagedPostgresAccessFunc: func(_ context.Context, _, grantee string) ([]flaps.ManagedPostgresAccess, error) {
					accessCalls++
					require.Equal(t, "analyst", grantee)

					return tt.access, tt.accessErr
				},
				UpdateManagedPostgresUserRoleFunc: func(context.Context, string, string, flaps.UpdateManagedPostgresUserRoleRequest) error {
					require.Zero(t, lists, "no list before the update")

					return apiAnswer(400, tt.body)
				},
			})
			ctx = mpgv2.NewContextWithClient(ctx, &mock.MpgV2Client{ListUsersFunc: func(context.Context, string) (mpgv2.ListUsersResponse, error) {
				return mpgv2.ListUsersResponse{Data: []mpgv2.User{publicUserToLegacy(tt.user)}}, nil
			}})

			err := RunUsersSetRole(ctx, "mpg-123")
			require.EqualError(t, err, tt.wantErr)
			require.Equal(t, tt.wantSuggestion, flyerr.GetErrorSuggestion(err))
			require.Equal(t, 1, lists)
			require.Equal(t, tt.wantAccess, accessCalls)
		})
	}
}

func TestUserRoleOptions(t *testing.T) {
	require.Equal(t, []string{"schema_admin", "writer", "reader"}, userRoleOptions(false))
	require.Equal(t, []string{"schema_admin", "writer", "reader", "custom"}, userRoleOptions(true))
}

// Only a user already known to be custom has nothing to lose by becoming
// custom, so set-role asks about every other one first.
func TestRunUsersSetRoleCustomConfirmation(t *testing.T) {
	for _, tt := range []struct {
		name        string
		role        string
		currentRole string
		yes         bool
		jsonOutput  bool
		listErr     error
		wantErr     string
		wantList    bool
		wantUpdate  bool
	}{
		{name: "built-in to custom without a terminal", role: "custom", currentRole: "writer", wantList: true, wantErr: "--yes flag must be specified when not running interactively"},
		{name: "built-in to custom with yes", role: "custom", currentRole: "writer", yes: true, wantUpdate: true},
		{name: "already custom", role: "custom", currentRole: "custom", wantList: true, wantUpdate: true},
		{name: "already custom, json", role: "custom", currentRole: "custom", jsonOutput: true, wantList: true, wantUpdate: true},
		{name: "built-in to custom, json", role: "custom", currentRole: "writer", jsonOutput: true, wantList: true, wantErr: "--yes flag must be specified when using --json"},
		{name: "no built-in role", role: "custom", wantList: true, wantErr: "--yes flag must be specified when not running interactively"},
		{name: "no built-in role with yes", role: "custom", yes: true, wantUpdate: true},
		{name: "user not listed", role: "custom", currentRole: "-", wantList: true, wantErr: "--yes flag must be specified when not running interactively"},
		{name: "user not listed with yes", role: "custom", currentRole: "-", yes: true, wantUpdate: true},
		{name: "to a built-in role", role: "reader", currentRole: "writer", wantUpdate: true},
		{name: "list failure", role: "custom", listErr: errors.New("list boom"), wantList: true, wantErr: "failed to list users: list boom"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stdout, _ := usersTestContext(t, tt.jsonOutput)
			require.NoError(t, flag.SetString(ctx, "username", "app_user"))
			require.NoError(t, flag.SetString(ctx, "role", tt.role))
			require.NoError(t, flag.FromContext(ctx).Set("yes", fmt.Sprint(tt.yes)))
			listed, updates := false, 0
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				ListManagedPostgresUsersWithSupportFunc: func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
					listed = true
					if tt.currentRole == "-" {
						return flaps.ManagedPostgresUserList{Users: []flaps.ManagedPostgresUser{{Username: "someone_else", Role: flaps.ManagedPostgresUserRoleWriter}}}, tt.listErr
					}

					return flaps.ManagedPostgresUserList{Users: []flaps.ManagedPostgresUser{{Username: "app_user", Role: flaps.ManagedPostgresUserRole(tt.currentRole), Roles: []string{}}}}, tt.listErr
				},
				UpdateManagedPostgresUserRoleFunc: func(context.Context, string, string, flaps.UpdateManagedPostgresUserRoleRequest) error {
					updates++

					return nil
				},
			})

			err := RunUsersSetRole(ctx, "mpg-123")
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				require.Empty(t, stdout.String())
			} else {
				require.NoError(t, err)
				require.Contains(t, stdout.String(), "User role updated successfully!")
			}
			require.Equal(t, tt.wantList, listed)
			require.Equal(t, tt.wantUpdate, updates == 1)
		})
	}
}

func TestRunUsersSetDatabases(t *testing.T) {
	for _, tt := range []struct {
		name           string
		username       string
		databases      []string
		all            bool
		yes            bool
		wakingFirst    bool // the cluster is waking on the first call
		publicErr      error
		wantReq        *flaps.SetManagedPostgresUserDatabasesRequest
		wantErr        string
		wantNotChanged string
		wantStdout     []string
	}{
		{
			name:       "limit to databases",
			username:   "analyst",
			databases:  []string{"app1", "app2"},
			yes:        true,
			wantReq:    &flaps.SetManagedPostgresUserDatabasesRequest{DatabasesLimited: true, Databases: []string{"app1", "app2"}},
			wantStdout: []string{"Updating databases for user analyst in cluster mpg-123...", "User databases updated successfully!", "Name: analyst", "Databases: app1, app2"},
		},
		{
			name:       "databases sorted and sent once",
			username:   "analyst",
			databases:  []string{"b", "a", "b"},
			yes:        true,
			wantReq:    &flaps.SetManagedPostgresUserDatabasesRequest{DatabasesLimited: true, Databases: []string{"a", "b"}},
			wantStdout: []string{"  Databases: a, b\n"},
		},
		{
			name:       "every database needs no confirmation",
			username:   "analyst",
			all:        true,
			wantReq:    &flaps.SetManagedPostgresUserDatabasesRequest{},
			wantStdout: []string{"Databases: all"},
		},
		{name: "both flags", username: "analyst", databases: []string{"app1"}, all: true, yes: true, wantErr: "use either --database or --all-databases"},
		{name: "neither flag", username: "analyst", wantErr: "--database or --all-databases must be specified when not running interactively"},
		{name: "username required", all: true, wantErr: "username must be specified with --username flag"},
		{name: "limiting needs yes", username: "analyst", databases: []string{"app1"}, wantErr: "--yes flag must be specified when not running interactively"},
		{
			name:           "cluster not updated yet",
			username:       "analyst",
			databases:      []string{"app1"},
			yes:            true,
			publicErr:      notUpdatedYetError(customNotAvailable),
			wantReq:        &flaps.SetManagedPostgresUserDatabasesRequest{DatabasesLimited: true, Databases: []string{"app1"}},
			wantErr:        "failed to update databases for user analyst",
			wantNotChanged: customNotAvailable,
		},
		{
			name:      "404 does not fall back",
			username:  "analyst",
			all:       true,
			publicErr: wrappedNotFound(),
			wantReq:   &flaps.SetManagedPostgresUserDatabasesRequest{},
			wantErr:   "failed to update databases for user analyst",
		},
		{
			name:      "token without write access",
			username:  "analyst",
			all:       true,
			publicErr: apiAnswer(404, clusterNotFoundBody),
			wantReq:   &flaps.SetManagedPostgresUserDatabasesRequest{},
			wantErr:   "your token doesn't have access to do this",
		},
		{
			name:        "waking cluster",
			username:    "analyst",
			all:         true,
			wakingFirst: true,
			wantReq:     &flaps.SetManagedPostgresUserDatabasesRequest{},
		},
		{
			name:      "refusal is not ambiguous",
			username:  "app_user",
			databases: []string{"app1"},
			yes:       true,
			publicErr: apiAnswer(400, `{"error":"user \"app_user\" isn't a custom user"}`),
			wantReq:   &flaps.SetManagedPostgresUserDatabasesRequest{DatabasesLimited: true, Databases: []string{"app1"}},
			wantErr:   `isn't a custom user`,
		},
		{
			name:      "no answer in time",
			username:  "analyst",
			databases: []string{"app1"},
			yes:       true,
			publicErr: apiAnswer(503, `{"error":"The cluster did not answer in time. The change may have been applied. Check before trying again."}`),
			wantReq:   &flaps.SetManagedPostgresUserDatabasesRequest{DatabasesLimited: true, Databases: []string{"app1"}},
			wantErr:   "The cluster did not answer in time. The change may have been applied. Check before trying again.",
		},
		{
			name:      "change did not finish",
			username:  "analyst",
			databases: []string{"app1"},
			yes:       true,
			publicErr: apiAnswer(500, `{"error":"the backend's text"}`),
			wantReq:   &flaps.SetManagedPostgresUserDatabasesRequest{DatabasesLimited: true, Databases: []string{"app1"}},
			wantErr:   "the backend's text",
		},
		{
			name:      "transport error",
			username:  "analyst",
			all:       true,
			publicErr: errors.New("connection reset"),
			wantReq:   &flaps.SetManagedPostgresUserDatabasesRequest{},
			wantErr:   "failed to update databases for user analyst: connection reset",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stdout, stderr := usersTestContext(t, false)
			if tt.username != "" {
				require.NoError(t, flag.SetString(ctx, "username", tt.username))
			}
			setDatabases(t, ctx, tt.databases...)
			if tt.all {
				require.NoError(t, flag.FromContext(ctx).Set("all-databases", "true"))
			}
			if tt.yes {
				require.NoError(t, flag.FromContext(ctx).Set("yes", "true"))
			}
			ctx = mpgv2.WithWakeWait(ctx, mpgv2.WakeWait{Timeout: time.Minute, Interval: time.Millisecond})
			var gotReq *flaps.SetManagedPostgresUserDatabasesRequest
			calls := 0
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{SetManagedPostgresUserDatabasesFunc: func(_ context.Context, id, username string, req flaps.SetManagedPostgresUserDatabasesRequest) error {
				calls++
				require.Equal(t, "mpg-123", id)
				require.Equal(t, tt.username, username)
				gotReq = &req
				if tt.wakingFirst && calls == 1 {
					return apiAnswer(409, wakingBody)
				}

				return tt.publicErr
			}})
			// The users list and the postgresv2 client are never needed: a nil
			// client panics if a fallback is attempted.
			ctx = mpgv2.NewContextWithClient(ctx, nil)

			err := RunUsersSetDatabases(ctx, "mpg-123")
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.NotContains(t, stdout.String(), "updated successfully")
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.wantReq, gotReq)
			switch {
			case tt.wantReq == nil:
				require.Zero(t, calls)
			case tt.wakingFirst:
				require.Equal(t, 2, calls)
			default:
				require.Equal(t, 1, calls)
			}
			if tt.wantNotChanged != "" {
				requireNotChanged(t, err, tt.wantNotChanged)
			}
			for _, want := range tt.wantStdout {
				require.Contains(t, stdout.String(), want)
			}
			if tt.wakingFirst {
				require.Equal(t, wakingNotice, stderr.String())
			} else {
				require.Empty(t, stderr.String())
			}
		})
	}
}

func TestRunUsersSetDatabasesJSON(t *testing.T) {
	for _, tt := range []struct {
		name      string
		databases []string
		all       bool
		want      string
	}{
		{name: "limited", databases: []string{"app1", "app2"}, want: `{"name":"analyst","databases_limited":true,"databases":["app1","app2"]}`},
		{name: "every database", all: true, want: `{"name":"analyst","databases_limited":false,"databases":[]}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stdout, stderr := usersTestContext(t, true)
			require.NoError(t, flag.SetString(ctx, "username", "analyst"))
			setDatabases(t, ctx, tt.databases...)
			if tt.all {
				require.NoError(t, flag.FromContext(ctx).Set("all-databases", "true"))
			}
			require.NoError(t, flag.FromContext(ctx).Set("yes", "true"))
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				SetManagedPostgresUserDatabasesFunc: func(context.Context, string, string, flaps.SetManagedPostgresUserDatabasesRequest) error {
					return nil
				},
			})
			ctx = mpgv2.NewContextWithClient(ctx, nil)

			require.NoError(t, RunUsersSetDatabases(ctx, "mpg-123"))
			// stdout is the JSON document alone, with no progress lines.
			require.JSONEq(t, tt.want, stdout.String())
			require.Empty(t, stderr.String())

			// users list --json prints the same fields the same way.
			var got map[string]any
			require.NoError(t, json.Unmarshal(stdout.Bytes(), &got))
			listCtx, listOut, _ := usersTestContext(t, true)
			listCtx = flapsutil.NewContextWithClient(listCtx, &mock.FlapsClient{
				ListManagedPostgresUsersWithSupportFunc: func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
					return flaps.ManagedPostgresUserList{Users: []flaps.ManagedPostgresUser{{Username: "analyst", Role: flaps.ManagedPostgresUserRoleCustom, DatabasesLimited: !tt.all, Databases: tt.databases}}}, nil
				},
				ListManagedPostgresAccessFunc: func(context.Context, string, string) ([]flaps.ManagedPostgresAccess, error) {
					return nil, nil
				},
			})
			require.NoError(t, RunUsersList(listCtx, "mpg-123"))
			var listed []map[string]any
			require.NoError(t, json.Unmarshal(listOut.Bytes(), &listed))
			require.Len(t, listed, 1)
			for key, value := range got {
				require.Equal(t, listed[0][key], value, key)
			}
		})
	}
}

func TestRunUsersDeleteRoutingAndYes(t *testing.T) {
	for _, tt := range []struct {
		name           string
		wakingFirst    bool // the cluster is waking on the first call
		publicErr      error
		legacyErr      error
		wantLegacy     bool
		wantErr        string
		wantExactErr   string
		wantSuggestion string
	}{
		{name: "public success"},
		{name: "classified 404 fallback", publicErr: flaps.ErrFlapsNotFound, wantLegacy: true},
		{name: "wrapped 404 legacy failure", publicErr: wrappedNotFound(), legacyErr: errors.New("legacy delete boom"), wantLegacy: true, wantExactErr: "failed to delete user: legacy delete boom"},
		{name: "gone authoritative", publicErr: apiAnswer(410, `{"error":"This cluster has been deleted"}`), wantExactErr: "cluster mpg-123 has been deleted"},
		{name: "missing user is the API's answer", publicErr: apiAnswer(404, `{"error":"User not found"}`), wantExactErr: "failed to delete user: User not found"},
		{name: "token without write access", publicErr: apiAnswer(404, clusterNotFoundBody), legacyErr: errors.New("legacy boom"), wantLegacy: true, wantExactErr: "failed to delete user: legacy boom", wantSuggestion: "Your token may not have write access to this cluster."},
		{name: "waking cluster", wakingFirst: true},
		{name: "deleted but sessions left", publicErr: apiAnswer(500, `{"error":"user \"analyst\" deleted, but ending its sessions failed; retry to end them: boom"}`), wantErr: "deleted, but ending its sessions failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stdout, stderr := usersTestContext(t, false)
			require.NoError(t, flag.SetString(ctx, "username", "old_user"))
			require.NoError(t, flag.FromContext(ctx).Set("yes", "true"))
			ctx = mpgv2.WithWakeWait(ctx, mpgv2.WakeWait{Timeout: time.Minute, Interval: time.Millisecond})
			publicCalls, legacyCalls := 0, 0
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{DeleteManagedPostgresUserFunc: func(_ context.Context, id, username string) error {
				publicCalls++
				require.Equal(t, "mpg-123", id)
				require.Equal(t, "old_user", username)
				if tt.wakingFirst && publicCalls == 1 {
					return apiAnswer(409, wakingBody)
				}

				return tt.publicErr
			}})
			ctx = mpgv2.NewContextWithClient(ctx, &mock.MpgV2Client{DeleteUserFunc: func(_ context.Context, id, username string) error {
				legacyCalls++

				return tt.legacyErr
			}})
			err := RunUsersDelete(ctx, "mpg-123")
			if tt.wantExactErr != "" {
				require.EqualError(t, err, tt.wantExactErr)
				require.NotContains(t, stdout.String(), "deleted successfully")
			} else if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
				require.Contains(t, stdout.String(), "User old_user deleted successfully from cluster mpg-123")
			}
			require.Equal(t, tt.wantSuggestion, flyerr.GetErrorSuggestion(err))
			if tt.wakingFirst {
				require.Equal(t, wakingNotice, stderr.String())
				require.Equal(t, 2, publicCalls)
			} else {
				require.Empty(t, stderr.String())
				require.Equal(t, 1, publicCalls)
			}
			require.Equal(t, tt.wantLegacy, legacyCalls == 1)
		})
	}
}

func TestUsersInteractiveListUsesSameFallbackPolicy(t *testing.T) {
	ctx, _, _ := usersTestContext(t, false)
	publicCalls, legacyCalls := 0, 0
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{ListManagedPostgresUsersWithSupportFunc: func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
		publicCalls++

		return flaps.ManagedPostgresUserList{}, wrappedNotFound()
	}})
	ctx = mpgv2.NewContextWithClient(ctx, &mock.MpgV2Client{ListUsersFunc: func(context.Context, string) (mpgv2.ListUsersResponse, error) {
		legacyCalls++

		return mpgv2.ListUsersResponse{Data: []mpgv2.User{{Name: "select_user", Role: "writer"}}}, nil
	}})
	users, err := listUsers(ctx, "mpg-123")
	require.NoError(t, err)
	require.Equal(t, []mpgv2.User{{Name: "select_user", Role: "writer"}}, users)
	require.Equal(t, 1, publicCalls)
	require.Equal(t, 1, legacyCalls)
}

func TestRunUsersRotatePassword(t *testing.T) {
	tests := []struct {
		name               string
		username           string
		killSessions       bool
		jsonOutput         bool
		credentials        flaps.ManagedPostgresUserCredentials
		rotateErr          error
		wantErr            string
		wantContains       []string
		wantNotContains    []string
		wantErrContains    []string
		wantErrNotContains []string
		wantJSON           string
	}{
		{
			name:            "success table output",
			username:        "app_user",
			killSessions:    false,
			credentials:     flaps.ManagedPostgresUserCredentials{Username: "app_user", Password: "newpass123"},
			wantContains:    []string{"Password rotated successfully!", "app_user", "newpass123"},
			wantNotContains: []string{"were terminated"},
		},
		{
			name:         "success with kill-sessions",
			username:     "app_user",
			killSessions: true,
			credentials:  flaps.ManagedPostgresUserCredentials{Username: "app_user", Password: "newpass456"},
			wantContains: []string{"Password rotated successfully!", "app_user", "newpass456", "Existing sessions for app_user were terminated."},
		},
		{
			name:        "JSON output",
			username:    "app_user",
			jsonOutput:  true,
			credentials: flaps.ManagedPostgresUserCredentials{Username: "app_user", Password: "newpass789"},
			wantJSON:    `{"username":"app_user","password":"newpass789"}`,
		},
		{
			name:            "error without kill-sessions",
			username:        "app_user",
			killSessions:    false,
			rotateErr:       errors.New("connection failed"),
			wantErr:         "failed to rotate password for user app_user",
			wantErrContains: []string{"may already have been rotated"},
		},
		{
			name:            "error with kill-sessions",
			username:        "app_user",
			killSessions:    true,
			rotateErr:       errors.New("connection failed"),
			wantErr:         "failed to rotate password for user app_user",
			wantErrContains: []string{"may already have been rotated", "session termination is a separate step"},
		},
		{
			name:    "non-interactive without username",
			wantErr: "username must be specified with --username flag when not running interactively",
		},
		{
			name:               "404 not found",
			username:           "app_user",
			rotateErr:          wrappedNotFound(),
			wantErr:            "failed to rotate password for user app_user",
			wantErrNotContains: []string{"may already have been rotated"},
		},
		{
			name:               "422 validation error",
			username:           "app_user",
			rotateErr:          &flaps.FlapsError{ResponseStatusCode: 422, OriginalError: errors.New("invalid input")},
			wantErr:            "failed to rotate password for user app_user",
			wantErrNotContains: []string{"may already have been rotated"},
		},
		{
			name:            "500 server error is ambiguous",
			username:        "app_user",
			rotateErr:       &flaps.FlapsError{ResponseStatusCode: 500, OriginalError: errors.New("internal server error")},
			wantErr:         "failed to rotate password for user app_user",
			wantErrContains: []string{"may already have been rotated"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stdout, stderr := usersTestContext(t, tt.jsonOutput)
			require.NoError(t, flag.FromContext(ctx).Set("yes", "true"))
			if tt.username != "" {
				require.NoError(t, flag.SetString(ctx, "username", tt.username))
			}
			if tt.killSessions {
				require.NoError(t, flag.FromContext(ctx).Set("kill-sessions", "true"))
			}

			rotateCalls := 0
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{RotateManagedPostgresUserPasswordFunc: func(_ context.Context, id, username string, req flaps.RotateManagedPostgresUserPasswordRequest) (flaps.ManagedPostgresUserCredentials, error) {
				rotateCalls++
				require.Equal(t, "mpg-123", id)
				if tt.username != "" {
					require.Equal(t, tt.username, username)
				}
				require.Equal(t, tt.killSessions, req.KillSessions)

				return tt.credentials, tt.rotateErr
			}})

			err := RunUsersRotatePassword(ctx, "mpg-123")
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}

			if err != nil {
				for _, want := range tt.wantErrContains {
					require.Contains(t, stderr.String(), want)
				}
				for _, notWant := range tt.wantErrNotContains {
					require.NotContains(t, stderr.String(), notWant)
				}
			}

			for _, want := range tt.wantContains {
				require.Contains(t, stdout.String(), want)
			}
			for _, notWant := range tt.wantNotContains {
				require.NotContains(t, stdout.String(), notWant)
			}

			if tt.wantJSON != "" {
				var got, want any
				require.NoError(t, json.Unmarshal(stdout.Bytes(), &got))
				require.NoError(t, json.Unmarshal([]byte(tt.wantJSON), &want))
				require.Equal(t, want, got)
			}

			if tt.username != "" {
				// A failed rotation must never be retried: a second call would
				// issue another password and invalidate the one just created.
				require.Equal(t, 1, rotateCalls)
			} else {
				require.Equal(t, 0, rotateCalls, "rotate should not be called when username is missing")
			}
		})
	}
}

func TestRunUsersRotatePasswordErrors(t *testing.T) {
	const taggedBody = `{"status":"sessions_not_terminated","error":"server-body-marker","password":"body-password-marker"}`
	flapsError := func(status int, body string) error {
		return &flaps.FlapsError{
			ResponseStatusCode: status,
			ResponseBody:       []byte(body),
			// SDK errors can retain server prose; generic handling deliberately preserves it.
			OriginalError: errors.New("server-body-marker: body-password-marker"),
		}
	}
	// Even if a server message suggests retrying or contains sensitive text,
	// the confirmed partial-success path must use only our fixed diagnostic.
	unsafeMessage := flapsError(500, taggedBody).(*flaps.FlapsError)
	unsafeMessage.OriginalError = errors.New("rotate again: body-password-marker")

	tests := []struct {
		name      string
		err       error
		confirmed bool
		clientErr bool
	}{
		{name: "tagged 500", err: flapsError(500, taggedBody), confirmed: true},
		{name: "tagged error ignores server prose", err: unsafeMessage, confirmed: true},
		{name: "wrapped tagged error", err: fmt.Errorf("rotate: %w", flapsError(500, taggedBody)), confirmed: true},
		{name: "tagged 503", err: flapsError(503, taggedBody), confirmed: true},
		{name: "tagged 599", err: flapsError(599, taggedBody), confirmed: true},
		{name: "exactly 64 KiB", err: flapsError(500, taggedBody+strings.Repeat(" ", 64*1024-len(taggedBody))), confirmed: true},
		{name: "other 5xx", err: flapsError(502, `{"error":"bad gateway"}`)},
		{name: "old code tag", err: flapsError(500, `{"code":"sessions_not_terminated"}`)},
		{name: "old server", err: flapsError(500, `{"error":"Password rotated, but we could not kill existing sessions."}`)},
		{name: "malformed", err: flapsError(500, `<html>server error</html>`)},
		{name: "empty", err: flapsError(500, "")},
		{name: "truncated", err: flapsError(500, `{"status":"sessions_not_terminated"`)},
		{name: "trailing garbage", err: flapsError(500, taggedBody+"garbage")},
		{name: "multiple objects", err: flapsError(500, taggedBody+`{}`)},
		{name: "nonstring status", err: flapsError(500, `{"status":123}`)},
		{name: "null status", err: flapsError(500, `{"status":null}`)},
		{name: "unknown status", err: flapsError(500, `{"status":"rotation_failed"}`)},
		{name: "status must match exactly", err: flapsError(500, `{"status":"sessions_not_terminated "}`)},
		{name: "status is case sensitive", err: flapsError(500, `{"status":"SESSIONS_NOT_TERMINATED"}`)},
		{name: "nested status", err: flapsError(500, `{"error":{"status":"sessions_not_terminated"}}`)},
		{name: "oversized body", err: flapsError(500, taggedBody+strings.Repeat(" ", 64*1024+1-len(taggedBody)))},
		{name: "tagged 400", err: flapsError(400, taggedBody), clientErr: true},
		{name: "wrapped tagged 422", err: fmt.Errorf("rotate: %w", flapsError(422, taggedBody)), clientErr: true},
		{name: "tagged 499", err: flapsError(499, taggedBody), clientErr: true},
		{name: "status outside 5xx", err: flapsError(600, taggedBody)},
		{name: "transport error", err: errors.New("connection reset")},
	}

	for _, tt := range tests {
		for _, jsonOutput := range []bool{false, true} {
			for _, killSessions := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/json=%t/kill-sessions=%t", tt.name, jsonOutput, killSessions), func(t *testing.T) {
					ctx, stdout, stderr := usersTestContext(t, jsonOutput)
					require.NoError(t, flag.FromContext(ctx).Set("yes", "true"))
					require.NoError(t, flag.SetString(ctx, "username", "app_user"))
					require.NoError(t, flag.FromContext(ctx).Set("kill-sessions", fmt.Sprint(killSessions)))
					rotateCalls, credentialCalls := 0, 0
					ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
						RotateManagedPostgresUserPasswordFunc: func(_ context.Context, id, username string, req flaps.RotateManagedPostgresUserPasswordRequest) (flaps.ManagedPostgresUserCredentials, error) {
							rotateCalls++
							require.Equal(t, "mpg-123", id)
							require.Equal(t, "app_user", username)
							require.Equal(t, killSessions, req.KillSessions)
							return flaps.ManagedPostgresUserCredentials{Username: "app_user", Password: "returned-password-marker"}, tt.err
						},
						GetManagedPostgresUserCredentialsFunc: func(_ context.Context, id, username string) (flaps.ManagedPostgresUserCredentials, error) {
							require.Equal(t, "mpg-123", id)
							require.Equal(t, "app_user", username)
							credentialCalls++
							return flaps.ManagedPostgresUserCredentials{Username: "app_user", Password: "recovered-current-password"}, nil
						},
					})
					ctx = mpgv2.NewContextWithClient(ctx, &mock.MpgV2Client{
						GetUserCredentialsFunc: func(context.Context, string, string) (mpgv2.GetUserCredentialsResponse, error) {
							credentialCalls++
							return mpgv2.GetUserCredentialsResponse{}, errors.New("unexpected legacy credential recovery")
						},
					})

					err := RunUsersRotatePassword(ctx, "mpg-123")
					require.Error(t, err, "partial success must still fail the command")
					require.Equal(t, 1, rotateCalls, "never retry a failed rotation")
					if tt.confirmed {
						require.Equal(t, 1, credentialCalls, "read current credentials once without rotating again")
					} else {
						require.Zero(t, credentialCalls, "only confirmed rotation permits recovery")
					}
					if tt.confirmed {
						require.Contains(t, stdout.String(), "recovered-current-password")
						require.NotContains(t, stdout.String(), "were terminated")
						if jsonOutput {
							var current flaps.ManagedPostgresUserCredentials
							require.NoError(t, json.Unmarshal(stdout.Bytes(), &current))
							require.Equal(t, flaps.ManagedPostgresUserCredentials{Username: "app_user", Password: "recovered-current-password"}, current)
						}
					} else if jsonOutput {
						require.Empty(t, stdout.String(), "no new JSON failure schema")
					} else {
						require.Equal(t, "Rotating password for user app_user in cluster mpg-123...\n", stdout.String())
					}
					if tt.confirmed {
						require.EqualError(t, err, "failed to terminate existing sessions after rotating password for user app_user")
						require.Equal(t, "Note: the password was rotated, but existing sessions could not be terminated. Existing sessions may still be active and need to be terminated manually.\n", stderr.String())
						require.NotContains(t, stderr.String()+err.Error(), "rotate again")
						for _, marker := range []string{"server-body-marker", "body-password-marker"} {
							require.NotContains(t, stdout.String()+stderr.String()+err.Error(), marker)
						}
					} else {
						require.ErrorIs(t, err, tt.err)
						require.ErrorContains(t, err, "failed to rotate password for user app_user")
						if tt.clientErr {
							require.Empty(t, stderr.String())
						} else {
							want := "Note: the password may already have been rotated. Check current credentials in the dashboard Connect tab or through the Get User Credentials API (https://docs.fly.io/api/machines/postgres-clusters/get-user-credentials) before considering another rotation.\n"
							if killSessions {
								want += "Note: with --kill-sessions, session termination is a separate step from rotation and may not have completed.\n"
							}
							require.Equal(t, want, stderr.String(), "preserve generic ambiguity behavior")
						}
					}
					require.NotContains(t, stdout.String()+stderr.String()+err.Error(), "returned-password-marker")
				})
			}
		}
	}
}

func TestRunUsersRotatePasswordRequiresConfirmation(t *testing.T) {
	for _, jsonOutput := range []bool{false, true} {
		for _, killSessions := range []bool{false, true} {
			t.Run(fmt.Sprintf("json=%t/kill=%t", jsonOutput, killSessions), func(t *testing.T) {
				ctx, stdout, stderr := usersTestContext(t, jsonOutput)
				require.NoError(t, flag.SetString(ctx, "username", "app_user"))
				require.NoError(t, flag.FromContext(ctx).Set("kill-sessions", fmt.Sprint(killSessions)))
				calls := 0
				ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{RotateManagedPostgresUserPasswordFunc: func(context.Context, string, string, flaps.RotateManagedPostgresUserPasswordRequest) (flaps.ManagedPostgresUserCredentials, error) {
					calls++
					return flaps.ManagedPostgresUserCredentials{}, nil
				}})
				err := RunUsersRotatePassword(ctx, "mpg-123")
				require.ErrorContains(t, err, "--yes flag must be specified")
				require.Zero(t, calls)
				require.Empty(t, stdout.String())
				require.Contains(t, stderr.String(), "DATABASE_URL")
				require.Contains(t, stderr.String(), "cannot be undone")
				require.Equal(t, killSessions, strings.Contains(stderr.String(), "Existing database sessions will also be terminated"))
			})
		}
	}
}

func TestRunUsersRotatePasswordRecoveryFailure(t *testing.T) {
	tests := []struct {
		name        string
		credentials flaps.ManagedPostgresUserCredentials
		err         error
	}{
		{"get error", flaps.ManagedPostgresUserCredentials{Password: "untrusted-get-password"}, errors.New("private-get-error")},
		{"mismatched username", flaps.ManagedPostgresUserCredentials{Username: "other_user", Password: "untrusted-get-password"}, nil},
		{"empty password", flaps.ManagedPostgresUserCredentials{Username: "app_user"}, nil},
	}
	for _, tt := range tests {
		for _, jsonOutput := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/json=%t", tt.name, jsonOutput), func(t *testing.T) {
				ctx, stdout, stderr := usersTestContext(t, jsonOutput)
				require.NoError(t, flag.SetString(ctx, "username", "app_user"))
				require.NoError(t, flag.FromContext(ctx).Set("yes", "true"))
				rotations, reads := 0, 0
				ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
					RotateManagedPostgresUserPasswordFunc: func(context.Context, string, string, flaps.RotateManagedPostgresUserPasswordRequest) (flaps.ManagedPostgresUserCredentials, error) {
						rotations++
						return flaps.ManagedPostgresUserCredentials{Password: "untrusted-rotation-password"}, &flaps.FlapsError{ResponseStatusCode: 500, ResponseBody: []byte(`{"status":"sessions_not_terminated"}`), OriginalError: errors.New("private-rotation-error")}
					},
					GetManagedPostgresUserCredentialsFunc: func(_ context.Context, clusterID, username string) (flaps.ManagedPostgresUserCredentials, error) {
						reads++
						require.Equal(t, "mpg-123", clusterID)
						require.Equal(t, "app_user", username)
						return tt.credentials, tt.err
					},
				})
				err := RunUsersRotatePassword(ctx, "mpg-123")
				require.ErrorContains(t, err, "dashboard Connect tab")
				require.ErrorContains(t, err, "Get User Credentials API (https://docs.fly.io/api/machines/postgres-clusters/get-user-credentials)")
				require.ErrorContains(t, err, "Another rotation will change the password again.")
				require.Equal(t, 1, rotations)
				require.Equal(t, 1, reads)
				for _, marker := range []string{"untrusted-rotation-password", "untrusted-get-password", "private-rotation-error", "private-get-error"} {
					require.NotContains(t, stdout.String()+stderr.String()+err.Error(), marker)
				}
				if jsonOutput {
					require.Empty(t, stdout.String())
				}
			})
		}
	}
}

type credentialOutputFailure struct{}

func (credentialOutputFailure) Write([]byte) (int, error) { return 0, errors.New("output unavailable") }
func TestRenderRotatedUserCredentialsOutputFailure(t *testing.T) {
	for _, jsonOutput := range []bool{false, true} {
		err := renderRotatedUserCredentials(credentialOutputFailure{}, flaps.ManagedPostgresUserCredentials{Username: "app_user", Password: "sensitive-password"}, jsonOutput, false, true)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "sensitive-password")
	}
}

func TestRunUsersRotatePasswordJSONDoesNotPrompt(t *testing.T) {
	for _, username := range []string{"", "app_user"} {
		ctx, stdout, _ := usersTestContext(t, true)
		io := iostreams.FromContext(ctx)
		io.SetStdinTTY(true)
		io.SetStdoutTTY(true)
		require.NoError(t, flag.SetString(ctx, "username", username))
		calls := 0
		ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{RotateManagedPostgresUserPasswordFunc: func(context.Context, string, string, flaps.RotateManagedPostgresUserPasswordRequest) (flaps.ManagedPostgresUserCredentials, error) {
			calls++
			return flaps.ManagedPostgresUserCredentials{}, nil
		}})
		err := RunUsersRotatePassword(ctx, "mpg-123")
		require.ErrorContains(t, err, "flag")
		require.Zero(t, calls)
		require.Empty(t, stdout.String())
	}
}

func TestRunUsersRotatePasswordRecoveryOutputFailure(t *testing.T) {
	for _, jsonOutput := range []bool{false, true} {
		ctx, _, stderr := usersTestContext(t, jsonOutput)
		iostreams.FromContext(ctx).Out = credentialOutputFailure{}
		require.NoError(t, flag.SetString(ctx, "username", "app_user"))
		require.NoError(t, flag.FromContext(ctx).Set("yes", "true"))
		mutations, reads := 0, 0
		ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
			RotateManagedPostgresUserPasswordFunc: func(context.Context, string, string, flaps.RotateManagedPostgresUserPasswordRequest) (flaps.ManagedPostgresUserCredentials, error) {
				mutations++
				return flaps.ManagedPostgresUserCredentials{}, &flaps.FlapsError{ResponseStatusCode: 500, ResponseBody: []byte(`{"status":"sessions_not_terminated"}`)}
			},
			GetManagedPostgresUserCredentialsFunc: func(context.Context, string, string) (flaps.ManagedPostgresUserCredentials, error) {
				reads++
				return flaps.ManagedPostgresUserCredentials{Username: "app_user", Password: "sensitive-current-password"}, nil
			},
		})
		err := RunUsersRotatePassword(ctx, "mpg-123")
		require.ErrorContains(t, err, "current credentials could not be displayed")
		require.Equal(t, 1, mutations)
		require.Equal(t, 1, reads)
		require.NotContains(t, err.Error()+stderr.String(), "sensitive-current-password")
	}
}

// With -u and no database flags, set-databases checks the user before any
// prompt. The terminal is interactive, but no prompt is reached.
func TestRunUsersSetDatabasesRefusesUsersBeforePrompting(t *testing.T) {
	for _, tt := range []struct {
		name    string
		users   []flaps.ManagedPostgresUser
		wantErr string
	}{
		{name: "missing user", users: []flaps.ManagedPostgresUser{{Username: "other", Role: flaps.ManagedPostgresUserRoleCustom}}, wantErr: `user "analyst" not found in cluster mpg-123`},
		{name: "built-in role", users: []flaps.ManagedPostgresUser{{Username: "analyst", Role: flaps.ManagedPostgresUserRoleWriter}}, wantErr: `user "analyst" isn't a custom user; only custom users can be limited to databases`},
		{name: "no built-in role", users: []flaps.ManagedPostgresUser{{Username: "analyst"}}, wantErr: `user "analyst" isn't a custom user; only custom users can be limited to databases`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stdout, _ := usersTestContext(t, false)
			io := iostreams.FromContext(ctx)
			io.SetStdinTTY(true)
			io.SetStdoutTTY(true)
			require.NoError(t, flag.SetString(ctx, "username", "analyst"))
			// Only the users list is served: a prompt or a write would fail.
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{ListManagedPostgresUsersWithSupportFunc: func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
				return flaps.ManagedPostgresUserList{Users: tt.users}, nil
			}})

			require.EqualError(t, RunUsersSetDatabases(ctx, "mpg-123"), tt.wantErr)
			require.Empty(t, stdout.String())
		})
	}
}

// A create user error from the public API names the cluster, shortens the
// body, keeps the Request ID and, when the user may exist, says to check.
func TestRunUsersCreatePublicAPIError(t *testing.T) {
	ctx, _, _ := usersTestContext(t, false)
	require.NoError(t, flag.SetString(ctx, "username", "new_user"))
	require.NoError(t, flag.SetString(ctx, "role", "writer"))
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{CreateManagedPostgresUserFunc: func(context.Context, string, flaps.CreateManagedPostgresUserRequest) (flaps.ManagedPostgresUser, error) {
		return flaps.ManagedPostgresUser{}, fmt.Errorf("failed to create Managed Postgres user: %w", &flaps.FlapsError{
			OriginalError:      errors.New("request returned non-2xx status: 502: <html>bad gateway</html>"),
			ResponseStatusCode: http.StatusBadGateway,
			ResponseBody:       []byte("<html>bad gateway</html>"),
			FlyRequestId:       "req-1",
		})
	}})

	err := RunUsersCreate(ctx, "mpg-123")
	require.EqualError(t, err, "failed to create user: the API returned status 502 for cluster mpg-123: <html>bad gateway</html>"+
		"; the user may have been created anyway, so run `fly mpg users list mpg-123` before retrying")
	require.Equal(t, "req-1", flaps.GetErrorRequestID(err))
}

// An ambiguous 502 or 503 may follow successful creation. Retrying would
// then fail with "already exists".
func TestRunUsersCreateIsNotRetried(t *testing.T) {
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	httpClient, err := fly.NewHTTPClient(nil, http.DefaultTransport)
	require.NoError(t, err)

	ctx, _, _ := usersTestContext(t, false)
	require.NoError(t, flag.SetString(ctx, "username", "new_user"))
	require.NoError(t, flag.SetString(ctx, "role", "writer"))
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{CreateManagedPostgresUserFunc: func(ctx context.Context, _ string, _ flaps.CreateManagedPostgresUserRequest) (flaps.ManagedPostgresUser, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, nil)
		require.NoError(t, err)
		res, err := httpClient.Do(req)
		require.NoError(t, err)
		res.Body.Close()

		return flaps.ManagedPostgresUser{}, &flaps.FlapsError{OriginalError: errors.New("unavailable"), ResponseStatusCode: res.StatusCode}
	}})

	require.Error(t, RunUsersCreate(ctx, "mpg-123"))
	require.Equal(t, 1, hits)
}

func TestRunUsersCreateWakingCluster(t *testing.T) {
	const unavailable = `{"error":"The cluster's pg-admin service is temporarily unavailable. Please retry shortly."}`
	const listHint = "fly mpg users list mpg-123"
	// The first call, and one every 5 seconds until 45 seconds have passed.
	var untilLimit []time.Duration
	for at := time.Duration(0); at <= 45*time.Second; at += 5 * time.Second {
		untilLimit = append(untilLimit, at)
	}
	stillWaking := slices.Repeat([]string{wakingBody}, len(untilLimit))
	for _, tc := range []struct {
		name     string
		status   int
		bodies   []string
		timeout  time.Duration
		wantAt   []time.Duration
		wantErr  string
		wantHint bool
	}{
		{name: "recovers", status: 503, bodies: []string{wakingBody}, wantAt: []time.Duration{0, 5 * time.Second}},
		{name: "still waking at the limit", status: 503, bodies: stillWaking, wantAt: untilLimit, wantErr: "The cluster is waking up."},
		{name: "ambiguous 503", status: 503, bodies: []string{unavailable}, wantAt: []time.Duration{0}, wantErr: "temporarily unavailable", wantHint: true},
		{name: "waking text without the status", status: 503, bodies: []string{`{"message":"The cluster is waking up. Please retry shortly."}`}, wantAt: []time.Duration{0}, wantErr: "The cluster is waking up.", wantHint: true},
		{name: "ambiguous 502", status: 502, bodies: []string{wakingBody}, wantAt: []time.Duration{0}, wantErr: "status 502", wantHint: true},
		{name: "ambiguous after waking", status: 503, bodies: []string{wakingBody, unavailable}, wantAt: []time.Duration{0, 5 * time.Second}, wantErr: "temporarily unavailable", wantHint: true},
		{name: "deadline during wait", status: 503, bodies: []string{wakingBody}, timeout: time.Second, wantAt: []time.Duration{0}, wantErr: "context deadline exceeded"},
		{name: "waking 409 recovers", status: 409, bodies: []string{wakingBody}, wantAt: []time.Duration{0, 5 * time.Second}},
		{name: "still waking 409 at the limit", status: 409, bodies: stillWaking, wantAt: untilLimit, wantErr: "The cluster is waking up."},
		{name: "wakes after 30 seconds", status: 409, bodies: stillWaking[:6], wantAt: untilLimit[:7]},
		{name: "paused 409", status: 409, bodies: []string{`{"error":"The cluster is paused."}`}, wantAt: []time.Duration{0}, wantErr: "The cluster is paused."},
		{name: "user exists 409", status: 409, bodies: []string{`{"error":"User already exists"}`}, wantAt: []time.Duration{0}, wantErr: "User already exists"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, stdout, stderr := usersTestContext(t, false)
				if tc.timeout != 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.timeout)
					defer cancel()
				}
				require.NoError(t, flag.SetString(ctx, "username", "new_user"))
				require.NoError(t, flag.SetString(ctx, "role", "writer"))

				var calls []time.Duration
				start := time.Now()
				ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{CreateManagedPostgresUserFunc: func(_ context.Context, id string, req flaps.CreateManagedPostgresUserRequest) (flaps.ManagedPostgresUser, error) {
					require.Equal(t, "mpg-123", id)
					require.Equal(t, flaps.CreateManagedPostgresUserRequest{Username: "new_user", Role: "writer"}, req)
					call := len(calls)
					calls = append(calls, time.Since(start))
					if call >= len(tc.bodies) {
						return flaps.ManagedPostgresUser{Username: req.Username, Role: flaps.ManagedPostgresUserRole(req.Role)}, nil
					}

					return flaps.ManagedPostgresUser{}, fmt.Errorf("create user: %w", &flaps.FlapsError{
						ResponseStatusCode: tc.status,
						ResponseBody:       []byte(tc.bodies[call]),
						FlyRequestId:       fmt.Sprintf("req-%d", call+1),
					})
				}})

				err := RunUsersCreate(ctx, "mpg-123")
				if tc.wantErr == "" {
					require.NoError(t, err)
					require.Contains(t, stdout.String(), "User created successfully!")
				} else {
					require.ErrorContains(t, err, tc.wantErr)
					require.Equal(t, tc.wantHint, strings.Contains(err.Error(), listHint))
					if tc.timeout == 0 {
						require.Equal(t, fmt.Sprintf("req-%d", len(tc.wantAt)), flaps.GetErrorRequestID(err))
					} else {
						require.ErrorIs(t, err, context.DeadlineExceeded)
					}
				}
				require.Equal(t, tc.wantAt, calls)
				wantNotice := ""
				if len(tc.wantAt) > 1 || tc.timeout != 0 {
					wantNotice = wakingNotice
				}
				require.Equal(t, wantNotice, stderr.String())
			})
		})
	}
}
