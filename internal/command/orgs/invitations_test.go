package orgs

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	genq "github.com/Khan/genqlient/graphql"

	"github.com/stretchr/testify/require"
)

type testInvitation struct {
	id, email string
	redeemed  bool
}

// invitationsAPI serves the invitations in pages of two, so every test also
// covers paging.
func invitationsAPI(invs ...testInvitation) *fakeAPI {
	return &fakeAPI{responses: map[string]func(map[string]any) string{
		"GetOrganizationInvitations": func(vars map[string]any) string {
			start := 0
			if after, _ := vars["after"].(string); after != "" {
				for i, inv := range invs {
					if inv.id == after {
						start = i + 1
					}
				}
			}
			end := min(start+2, len(invs))

			// The API returns the newest first, so the command must sort.
			nodes := []map[string]any{}
			for i, inv := range invs[start:end] {
				n := map[string]any{
					"id":         inv.id,
					"email":      inv.email,
					"createdAt":  time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC).Add(-time.Duration(start+i) * time.Hour),
					"redeemed":   inv.redeemed,
					"redeemedAt": nil,
					"inviter":    map[string]any{"email": "alice@example.com"},
				}
				if inv.redeemed {
					n["redeemedAt"] = "2026-12-02T10:00:00Z"
				}
				nodes = append(nodes, n)
			}
			cursor := ""
			if end > 0 {
				cursor = invs[end-1].id
			}
			b, _ := json.Marshal(map[string]any{"organization": map[string]any{
				"slug": "acme",
				"invitations": map[string]any{
					"pageInfo": map[string]any{"hasNextPage": end < len(invs), "endCursor": cursor},
					"nodes":    nodes,
				},
			}})

			return string(b)
		},
		"DeleteOrganizationInvitation": func(map[string]any) string {
			return `{"deleteOrganizationInvitation":{"organization":{"id":"org-id"}}}`
		},
	}}
}

var testInvitations = []testInvitation{
	{"i1", "bob@example.com", false},
	{"i2", "carol@example.com", true},
	{"i3", "dave@example.com", false},
	{"i4", "Bob@Example.com", false},
	{"i5", "erin@example.com", false},
}

func TestInvitationsList(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"pending only, oldest first", []string{"acme"}, []string{"i5", "i4", "i3", "i1"}},
		{"all", []string{"acme", "--all"}, []string{"i5", "i4", "i3", "i2", "i1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := invitationsAPI(testInvitations...)
			out, err := runOrgsCommand(t, newInvitationsList(), runInvitationsList, api, true, tc.args...)
			require.NoError(t, err)

			var got []invitation
			require.NoError(t, json.Unmarshal([]byte(out), &got))
			ids := []string{}
			for _, inv := range got {
				ids = append(ids, inv.ID)
				require.Equal(t, "alice@example.com", inv.InvitedBy)
				require.Equal(t, inv.Accepted, inv.AcceptedAt != nil)
			}
			require.Equal(t, tc.want, ids)
			require.Len(t, api.calls, 3, "five invitations take three pages")
			requireSnakeCaseKeys(t, out)
		})
	}
}

// requireSnakeCaseKeys checks that invitations printed by --json use
// snake_case keys, like the rest of flyctl's --json output.
func requireSnakeCaseKeys(t *testing.T, out string) {
	t.Helper()

	var raw []map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &raw))
	require.NotEmpty(t, raw)
	for _, inv := range raw {
		require.Contains(t, inv, "invited_by")
		require.Contains(t, inv, "created_at")
		require.NotContains(t, inv, "invitedBy")
		require.NotContains(t, inv, "createdAt")
		require.NotContains(t, inv, "acceptedAt")
		if inv["accepted"] == true {
			require.Contains(t, inv, "accepted_at")
		}
	}
}

func TestInvitationsRevokeJSON(t *testing.T) {
	out, err := runOrgsCommand(t, newInvitationsRevoke(), runInvitationsRevoke, invitationsAPI(testInvitations...), true, "acme", "BOB@example.com")
	require.NoError(t, err)
	requireSnakeCaseKeys(t, out)
}

func TestInvitationsListEmpty(t *testing.T) {
	api := invitationsAPI(testInvitation{"i2", "carol@example.com", true})

	out, err := runOrgsCommand(t, newInvitationsList(), runInvitationsList, api, false, "acme")
	require.NoError(t, err)
	require.Contains(t, out, "No pending invitations to acme")

	out, err = runOrgsCommand(t, newInvitationsList(), runInvitationsList, invitationsAPI(), true, "acme")
	require.NoError(t, err)
	require.JSONEq(t, "[]", out, "--json prints an empty list, not null")
}

func TestInvitationsRevoke(t *testing.T) {
	for _, tc := range []struct {
		name        string
		email       string
		wantDeleted []string
		wantErr     string
	}{
		{"exact email only", "bob@example.com", []string{"i1"}, ""},
		{"every pending invitation differing only in case", "BOB@example.com", []string{"i4", "i1"}, ""},
		{"no Unicode case folding", "\u212Aate@example.com", nil, "no pending invitation"},
		{"one invitation", "dave@example.com", []string{"i3"}, ""},
		{"accepted", "carol@example.com", nil, "already accepted"},
		{"unknown", "zed@example.com", nil, "no pending invitation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := invitationsAPI(testInvitations...)
			_, err := runOrgsCommand(t, newInvitationsRevoke(), runInvitationsRevoke, api, false, "acme", tc.email)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}

			var deleted []string
			for i, c := range api.calls {
				if c == "DeleteOrganizationInvitation" {
					deleted = append(deleted, api.vars[i]["invitationId"].(string))
				}
			}
			require.Equal(t, tc.wantDeleted, deleted)
		})
	}
}

// When one of several revocations fails, the error says how many were
// already revoked, so the caller knows the command stopped partway.
func TestInvitationsRevokeReportsPartialRevoke(t *testing.T) {
	api := invitationsAPI(testInvitations...)
	inner := api.client()
	deletes := 0
	_, err := runOrgsCommandWith(t, newInvitationsRevoke(), runInvitationsRevoke, func(ctx context.Context, req *genq.Request, resp *genq.Response) error {
		if req.OpName == "DeleteOrganizationInvitation" {
			deletes++
			if deletes == 2 {
				return errors.New("boom")
			}
		}

		return inner(ctx, req, resp)
	}, "acme", "BOB@example.com")

	require.ErrorContains(t, err, "boom")
	require.ErrorContains(t, err, "1 other invitation(s) for BOB@example.com were already revoked")
}

func TestInvitationsListEmptyWithAll(t *testing.T) {
	out, err := runOrgsCommand(t, newInvitationsList(), runInvitationsList, invitationsAPI(), false, "acme", "--all")
	require.NoError(t, err)
	require.Contains(t, out, "No invitations to acme")
}

// Nodes in the connection are nullable; a null one isn't an invitation.
func TestInvitationsListSkipsNullNodes(t *testing.T) {
	api := &fakeAPI{responses: map[string]func(map[string]any) string{
		"GetOrganizationInvitations": func(map[string]any) string {
			return `{"organization":{"slug":"acme","invitations":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[null,{"id":"i1","email":"bob@example.com","createdAt":"2026-12-01T10:00:00Z","redeemed":false,"redeemedAt":null,"inviter":{"email":"alice@example.com"}}]}}}`
		},
	}}

	out, err := runOrgsCommand(t, newInvitationsList(), runInvitationsList, api, true, "acme")
	require.NoError(t, err)

	var got []invitation
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Len(t, got, 1)
	require.Equal(t, "i1", got[0].ID)
}

func TestInvitationsListTable(t *testing.T) {
	out, err := runOrgsCommand(t, newInvitationsList(), runInvitationsList, invitationsAPI(testInvitations...), false, "acme")
	require.NoError(t, err)

	for _, want := range []string{"bob@example.com", "dave@example.com", "erin@example.com", "alice@example.com", "INVITED BY"} {
		require.Contains(t, out, want)
	}
	require.NotContains(t, out, "carol@example.com", "accepted invitations are left out without --all")
}

func TestInvitationsAPIErrors(t *testing.T) {
	t.Run("list", func(t *testing.T) {
		api := &fakeAPI{responses: map[string]func(map[string]any) string{}}
		_, err := runOrgsCommand(t, newInvitationsList(), runInvitationsList, api, false, "acme")
		require.ErrorContains(t, err, "failed listing the invitations to acme")
	})

	t.Run("revoke", func(t *testing.T) {
		api := invitationsAPI(testInvitations...)
		delete(api.responses, "DeleteOrganizationInvitation")
		out, err := runOrgsCommand(t, newInvitationsRevoke(), runInvitationsRevoke, api, false, "acme", "dave@example.com")
		require.ErrorContains(t, err, "failed revoking the invitation for dave@example.com to acme")
		require.NotContains(t, err.Error(), "already revoked", "nothing was revoked before the failure")
		require.Empty(t, out)
	})
}
