package orgs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	genq "github.com/Khan/genqlient/graphql"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

// fakeAPI answers genqlient operations by name and records the variables of
// each call.
type fakeAPI struct {
	responses map[string]func(vars map[string]any) string
	calls     []string
	vars      []map[string]any
}

func (f *fakeAPI) client() mock.GraphQLClient {
	return func(_ context.Context, req *genq.Request, resp *genq.Response) error {
		encoded, err := json.Marshal(req.Variables)
		if err != nil {
			return err
		}
		vars := map[string]any{}
		if err := json.Unmarshal(encoded, &vars); err != nil {
			return err
		}
		f.calls = append(f.calls, req.OpName)
		f.vars = append(f.vars, vars)

		respond, ok := f.responses[req.OpName]
		if !ok {
			return fmt.Errorf("unexpected operation %s", req.OpName)
		}

		return json.Unmarshal([]byte(respond(vars)), resp.Data)
	}
}

// varsOf returns the variables of the first call to op, or nil.
func (f *fakeAPI) varsOf(op string) map[string]any {
	for i, c := range f.calls {
		if c == op {
			return f.vars[i]
		}
	}

	return nil
}

// runOrgsCommand runs an orgs subcommand with args against api, and returns
// what it printed.
func runOrgsCommand(t *testing.T, cmd *cobra.Command, run func(context.Context) error, api *fakeAPI, jsonOut bool, args ...string) (string, error) {
	t.Helper()

	return runOrgsCommandJSON(t, cmd, run, api.client(), jsonOut, args...)
}

// runOrgsCommandWith runs an orgs subcommand against a GraphQL client.
func runOrgsCommandWith(t *testing.T, cmd *cobra.Command, run func(context.Context) error, client mock.GraphQLClient, args ...string) (string, error) {
	t.Helper()

	return runOrgsCommandJSON(t, cmd, run, client, false, args...)
}

func runOrgsCommandJSON(t *testing.T, cmd *cobra.Command, run func(context.Context) error, client mock.GraphQLClient, jsonOut bool, args ...string) (string, error) {
	t.Helper()
	t.Setenv("FLY_ORG", "")

	io, _, out, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), io)
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: jsonOut})
	ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
		GetOrganizationFunc: func(_ context.Context, slug string) (*uiex.Organization, error) {
			return &uiex.Organization{ID: slug + "-id", Slug: slug}, nil
		},
	})
	ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
		GenqClientFunc: func() genq.Client { return client },
	})

	require.NoError(t, cmd.Flags().Parse(args))
	err := run(flag.NewContext(ctx, cmd.Flags()))

	return out.String(), err
}

type testMember struct {
	id, email, role, alerts string
}

func membersAPI(viewer string, members ...testMember) *fakeAPI {
	return &fakeAPI{responses: map[string]func(map[string]any) string{
		// One member per page, so counting admins must read every page.
		"GetOrganizationMembers": func(vars map[string]any) string {
			start := 0
			if after, _ := vars["after"].(string); after != "" {
				for i, m := range members {
					if m.id == after {
						start = i + 1
					}
				}
			}
			end := min(start+1, len(members))

			edges := []map[string]any{}
			for _, m := range members[start:end] {
				edges = append(edges, map[string]any{
					"role":          m.role,
					"alertsEnabled": m.alerts,
					"node":          map[string]any{"id": m.id, "email": m.email},
				})
			}
			cursor := ""
			if end > 0 {
				cursor = members[end-1].id
			}
			b, _ := json.Marshal(map[string]any{
				"organization": map[string]any{"id": "org-id", "slug": "acme", "members": map[string]any{
					"pageInfo": map[string]any{"hasNextPage": end < len(members), "endCursor": cursor},
					"edges":    edges,
				}},
				"viewer": map[string]any{"__typename": "User", "email": viewer},
			})

			return string(b)
		},
		"UpdateOrganizationMembership": func(map[string]any) string {
			return `{"updateOrganizationMembership":{"organization":{"id":"org-id"}}}`
		},
	}}
}

func TestMembersUpdate(t *testing.T) {
	alice := testMember{"u-alice", "alice@example.com", "ADMIN", "ENABLED"}
	bob := testMember{"u-bob", "bob@example.com", "MEMBER", "ENABLED"}
	carol := testMember{"u-carol", "carol@example.com", "ADMIN", "NOT_ENABLED"}

	for _, tc := range []struct {
		name    string
		members []testMember
		args    []string
		// wantVars are the mutation's variables; nil means no mutation.
		wantVars map[string]any
		wantErr  string
		// wantNonInteractive means the command needed --yes.
		wantNonInteractive bool
		wantOut            string
		// viewer is the caller's email; nil means alice.
		viewer *string
	}{
		{
			name:     "promote with --yes keeps alerts",
			members:  []testMember{alice, bob},
			args:     []string{"acme", "bob@example.com", "--role", "admin", "--yes"},
			wantVars: map[string]any{"organizationId": "org-id", "userId": "u-bob", "role": "ADMIN", "alertsEnabled": "ENABLED"},
			wantOut:  "bob@example.com is now an admin in acme, with email alerts on",
		},
		{
			name:               "promote needs --yes without a terminal",
			members:            []testMember{alice, bob},
			args:               []string{"acme", "bob@example.com", "--role", "admin"},
			wantNonInteractive: true,
		},
		{
			name:     "alerts only needs no confirmation and keeps the role",
			members:  []testMember{alice, bob},
			args:     []string{"acme", "bob@example.com", "--alerts", "off"},
			wantVars: map[string]any{"organizationId": "org-id", "userId": "u-bob", "role": "MEMBER", "alertsEnabled": "NOT_ENABLED"},
		},
		{
			name:     "demote another admin needs no confirmation",
			members:  []testMember{alice, bob, carol},
			args:     []string{"acme", "carol@example.com", "--role", "member"},
			wantVars: map[string]any{"organizationId": "org-id", "userId": "u-carol", "role": "MEMBER", "alertsEnabled": "NOT_ENABLED"},
		},
		{
			name:               "demote yourself needs --yes",
			members:            []testMember{alice, carol},
			args:               []string{"acme", "alice@example.com", "--role", "member"},
			wantNonInteractive: true,
		},
		{
			name:     "demote yourself with --yes",
			members:  []testMember{alice, carol},
			args:     []string{"acme", "alice@example.com", "--role", "member", "--yes"},
			wantVars: map[string]any{"organizationId": "org-id", "userId": "u-alice", "role": "MEMBER", "alertsEnabled": "ENABLED"},
		},
		{
			name:               "a token with no email confirms any demotion",
			members:            []testMember{alice, carol},
			args:               []string{"acme", "carol@example.com", "--role", "member"},
			viewer:             new(string),
			wantNonInteractive: true,
		},
		{
			name:     "an exact email wins over one differing in case",
			members:  []testMember{alice, bob, {"u-bob2", "Bob@example.com", "MEMBER", "ENABLED"}},
			args:     []string{"acme", "bob@example.com", "--alerts", "off"},
			wantVars: map[string]any{"organizationId": "org-id", "userId": "u-bob", "role": "MEMBER", "alertsEnabled": "NOT_ENABLED"},
		},
		{
			name:    "several case-insensitive matches are an error",
			members: []testMember{alice, bob, {"u-bob2", "Bob@example.com", "MEMBER", "ENABLED"}},
			args:    []string{"acme", "BOB@example.com", "--alerts", "off"},
			wantErr: "more than one member of acme matches",
		},
		{
			name:    "no Unicode case folding",
			members: []testMember{alice, {"u-kate", "kate@example.com", "MEMBER", "ENABLED"}},
			args:    []string{"acme", "\u212Aate@example.com", "--role", "admin", "--yes"},
			wantErr: "isn't a member",
		},
		{
			name:    "never demote the last admin",
			members: []testMember{alice, bob},
			args:    []string{"acme", "alice@example.com", "--role", "member", "--yes"},
			wantErr: "the only admin",
		},
		{
			name:     "email matches in any case",
			members:  []testMember{alice, bob},
			args:     []string{"acme", "Bob@Example.com", "--alerts", "off"},
			wantVars: map[string]any{"organizationId": "org-id", "userId": "u-bob", "role": "MEMBER", "alertsEnabled": "NOT_ENABLED"},
		},
		{
			name:    "no change makes no call",
			members: []testMember{alice, bob},
			args:    []string{"acme", "bob@example.com", "--role", "member", "--alerts", "on"},
			wantOut: "nothing changed",
		},
		{
			name:    "not a member",
			members: []testMember{alice},
			args:    []string{"acme", "dave@example.com", "--role", "admin", "--yes"},
			wantErr: "isn't a member of acme",
		},
		{
			name:    "nothing to change",
			members: []testMember{alice, bob},
			args:    []string{"acme", "bob@example.com"},
			wantErr: "nothing to change",
		},
		{
			name:    "bad role",
			members: []testMember{alice, bob},
			args:    []string{"acme", "bob@example.com", "--role", "owner"},
			wantErr: `invalid --role "owner"`,
		},
		{
			name:    "bad alerts",
			members: []testMember{alice, bob},
			args:    []string{"acme", "bob@example.com", "--alerts", "maybe"},
			wantErr: `invalid --alerts "maybe"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			viewer := "alice@example.com"
			if tc.viewer != nil {
				viewer = *tc.viewer
			}
			api := membersAPI(viewer, tc.members...)
			out, err := runOrgsCommand(t, newMembersUpdate(), runMembersUpdate, api, false, tc.args...)

			switch {
			case tc.wantNonInteractive:
				require.True(t, prompt.IsNonInteractive(err), "got %v", err)
				require.ErrorContains(t, err, "--yes")
			case tc.wantErr != "":
				require.ErrorContains(t, err, tc.wantErr)
			default:
				require.NoError(t, err)
			}

			require.Equal(t, tc.wantVars, api.varsOf("UpdateOrganizationMembership"))
			if tc.wantOut != "" {
				require.Contains(t, out, tc.wantOut)
			}
		})
	}
}

func TestMembersUpdateJSON(t *testing.T) {
	api := membersAPI("alice@example.com",
		testMember{"u-alice", "alice@example.com", "ADMIN", "ENABLED"},
		testMember{"u-bob", "bob@example.com", "MEMBER", "ENABLED"},
	)

	out, err := runOrgsCommand(t, newMembersUpdate(), runMembersUpdate, api, true, "acme", "bob@example.com", "--alerts", "off")
	require.NoError(t, err)
	require.JSONEq(t, `{"organization":"acme","email":"bob@example.com","role":"member","alerts":"off","changed":true}`, out)
}

// In a terminal, the answer decides: yes sends the change, no sends nothing.
// Changes that don't need confirmation never ask.
func TestMembersUpdateConfirmation(t *testing.T) {
	alice := testMember{"u-alice", "alice@example.com", "ADMIN", "ENABLED"}
	bob := testMember{"u-bob", "bob@example.com", "MEMBER", "ENABLED"}
	carol := testMember{"u-carol", "carol@example.com", "ADMIN", "ENABLED"}

	for _, tc := range []struct {
		name       string
		members    []testMember
		args       []string
		answer     bool
		answerErr  error
		wantAsked  string // part of the question; "" means no question
		wantUpdate bool
		wantErr    string
	}{
		{"promote, yes", []testMember{alice, bob}, []string{"acme", "bob@example.com", "--role", "admin"}, true, nil, "Make bob@example.com an admin of acme?", true, ""},
		{"promote, no", []testMember{alice, bob}, []string{"acme", "bob@example.com", "--role", "admin"}, false, nil, "Make bob@example.com an admin", false, "cancelled; nothing changed"},
		{"promote, prompt fails", []testMember{alice, bob}, []string{"acme", "bob@example.com", "--role", "admin"}, false, errors.New("interrupted"), "Make bob@example.com an admin", false, "interrupted"},
		{"demote yourself, no", []testMember{alice, carol}, []string{"acme", "alice@example.com", "--role", "member"}, false, nil, "Remove admin from alice@example.com in acme?", false, "cancelled"},
		{"promote with --yes doesn't ask", []testMember{alice, bob}, []string{"acme", "bob@example.com", "--role", "admin", "--yes"}, false, nil, "", true, ""},
		{"alerts don't ask", []testMember{alice, bob}, []string{"acme", "bob@example.com", "--alerts", "off"}, false, nil, "", true, ""},
		{"demoting someone else doesn't ask", []testMember{alice, carol}, []string{"acme", "carol@example.com", "--role", "member"}, false, nil, "", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked string
			orig := memberConfirmPrompt
			t.Cleanup(func() { memberConfirmPrompt = orig })
			memberConfirmPrompt = func(_ context.Context, q string) (bool, error) {
				asked = q

				return tc.answer, tc.answerErr
			}

			api := membersAPI("alice@example.com", tc.members...)
			_, err := runOrgsCommand(t, newMembersUpdate(), runMembersUpdate, api, false, tc.args...)

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			if tc.wantAsked == "" {
				require.Empty(t, asked, "no question expected")
			} else {
				require.Contains(t, asked, tc.wantAsked)
			}
			require.Equal(t, tc.wantUpdate, api.varsOf("UpdateOrganizationMembership") != nil)
		})
	}
}

// API failures are returned with what was being done, never reported as
// success.
func TestMembersUpdateAPIErrors(t *testing.T) {
	alice := testMember{"u-alice", "alice@example.com", "ADMIN", "ENABLED"}
	bob := testMember{"u-bob", "bob@example.com", "MEMBER", "ENABLED"}

	t.Run("lookup", func(t *testing.T) {
		api := &fakeAPI{responses: map[string]func(map[string]any) string{}}
		out, err := runOrgsCommand(t, newMembersUpdate(), runMembersUpdate, api, false, "acme", "bob@example.com", "--alerts", "off")
		require.ErrorContains(t, err, "failed looking up the members of acme")
		require.Empty(t, out)
	})

	t.Run("update", func(t *testing.T) {
		api := membersAPI("alice@example.com", alice, bob)
		delete(api.responses, "UpdateOrganizationMembership")
		out, err := runOrgsCommand(t, newMembersUpdate(), runMembersUpdate, api, false, "acme", "bob@example.com", "--alerts", "off")
		require.ErrorContains(t, err, "failed updating bob@example.com in acme")
		require.Empty(t, out)
	})
}
