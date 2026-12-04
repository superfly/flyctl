package sprites

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSSHKeysListPages(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page_token") == "" {
			writeJSONResponse(w, map[string]any{
				"data":       []any{map[string]any{"fingerprint": "SHA256:aaa", "title": "laptop", "created_at_ms": 1764547200000, "last_used_at_ms": nil, "revoked_at_ms": nil}},
				"pagination": map[string]any{"page_size": 100, "next_page_token": "p2"},
			})

			return
		}

		writeJSONResponse(w, map[string]any{
			"data":       []any{map[string]any{"fingerprint": "SHA256:bbb", "title": "ci", "created_at_ms": 1764547200000, "revoked_at_ms": 1764633600000}},
			"pagination": map[string]any{"page_size": 100, "next_page_token": nil},
		})
	})

	e := newEnv(t, newSSHKeysList())
	require.NoError(t, runSSHKeysList(e.ctx, testSession(api)))

	assert.Equal(t, []string{"GET /v1/ssh-keys?page_size=100", "GET /v1/ssh-keys?page_size=100&page_token=p2"}, api.requests)

	out := e.out.String()
	assert.Contains(t, out, "SHA256:aaa")
	assert.Contains(t, out, "laptop")
	assert.Contains(t, out, "2025-12-01T00:00:00Z")
	assert.Contains(t, out, "never")
	assert.Contains(t, out, "SHA256:bbb")
	assert.Contains(t, out, "2025-12-02T00:00:00Z", "revoked keys say when")

	e = newEnv(t, newSSHKeysList(), "--json")
	require.NoError(t, runSSHKeysList(e.ctx, testSession(api)))
	assert.JSONEq(t, `[
		{"fingerprint":"SHA256:aaa","title":"laptop","created_at_ms":1764547200000,"last_used_at_ms":null,"revoked_at_ms":null},
		{"fingerprint":"SHA256:bbb","title":"ci","created_at_ms":1764547200000,"revoked_at_ms":1764633600000}
	]`, e.out.String())
}

func TestSSHKeysListEmpty(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, map[string]any{"data": []any{}, "pagination": map[string]any{"next_page_token": nil}})
	})

	e := newEnv(t, newSSHKeysList())
	require.NoError(t, runSSHKeysList(e.ctx, testSession(api)))
	assert.Equal(t, "No SSH keys are authorized for organization acme\n", e.out.String())

	e = newEnv(t, newSSHKeysList(), "--json")
	require.NoError(t, runSSHKeysList(e.ctx, testSession(api)))
	assert.JSONEq(t, `[]`, e.out.String())
}

func TestSSHKeysRevoke(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte(`{"type":"ssh_key","fingerprint":"SHA256:aaa","revoked_at_ms":1}` + "\n"))
	})

	e := newEnv(t, newSSHKeysRevoke(), "SHA256:aaa", "--yes")
	require.NoError(t, runSSHKeysRevoke(e.ctx, testSession(api)))

	assert.Equal(t, []string{"POST /v1/ssh-keys/revoke"}, api.requests)
	assert.JSONEq(t, `{"fingerprint":"SHA256:aaa"}`, api.bodies[0])
	assert.Contains(t, e.out.String(), "Revoked SSH key SHA256:aaa")

	e = newEnv(t, newSSHKeysRevoke(), "SHA256:aaa", "--yes", "--json")
	require.NoError(t, runSSHKeysRevoke(e.ctx, testSession(api)))
	assert.JSONEq(t, `{"fingerprint":"SHA256:aaa","revoked_at_ms":1}`, e.out.String())
}

func TestSSHKeysRevokeErrors(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte(`{"type":"error","reason":"not_found"}` + "\n"))
	})

	e := newEnv(t, newSSHKeysRevoke(), "SHA256:nope", "--yes")
	assert.EqualError(t, runSSHKeysRevoke(e.ctx, testSession(api)), "failed to revoke SSH key SHA256:nope: not found")

	// Not running interactively, revoking needs --yes.
	e = newEnv(t, newSSHKeysRevoke(), "SHA256:aaa")
	assert.ErrorContains(t, runSSHKeysRevoke(e.ctx, testSession(api)), "revoking an SSH key needs confirmation")
	assert.Len(t, api.requests, 1, "nothing is sent without confirmation")
}
