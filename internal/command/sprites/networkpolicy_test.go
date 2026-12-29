package sprites

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const policyReply = `{"rules":[
	{"domain":"api.example.com","action":"allow","methods":["GET","POST"],"paths":["/v1/*"]},
	{"include":"package-registries"},
	{"address":"203.0.113.0/24","protocol":"tcp","port":443,"action":"deny"}
]}`

func TestNetworkPolicyShow(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(policyReply))
	})

	e := newEnv(t, newNetworkPolicyShow(), "dev")
	require.NoError(t, runNetworkPolicyShow(e.ctx, testSession(api)))

	assert.Equal(t, []string{"GET /v1/sprites/dev/policy/network"}, api.requests)

	out := e.out.String()
	assert.Contains(t, out, "api.example.com")
	assert.Contains(t, out, "methods GET,POST; paths /v1/*")
	assert.Contains(t, out, "preset package-registries")
	assert.Contains(t, out, "tcp/443")
}

func TestNetworkPolicyShowJSONRoundTrips(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(policyReply))
	})

	e := newEnv(t, newNetworkPolicyShow(), "dev", "--json")
	require.NoError(t, runNetworkPolicyShow(e.ctx, testSession(api)))
	assert.JSONEq(t, policyReply, e.out.String(), "--json prints what set --file reads")
}

func TestNetworkPolicyShowEmpty(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, map[string]any{"rules": []any{}})
	})

	e := newEnv(t, newNetworkPolicyShow(), "dev")
	require.NoError(t, runNetworkPolicyShow(e.ctx, testSession(api)))
	assert.Contains(t, e.out.String(), "has no network policy rules")

	e = newEnv(t, newNetworkPolicyShow(), "dev", "--json")
	require.NoError(t, runNetworkPolicyShow(e.ctx, testSession(api)))
	assert.JSONEq(t, `{"rules":[]}`, e.out.String())
}

func TestNetworkPolicySetSendsTheFile(t *testing.T) {
	// The API answers with the policy as stored, which is what's reported.
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, map[string]any{"rules": []any{map[string]any{"include": "defaults"}}})
	})

	path := filepath.Join(t.TempDir(), "policy.json")
	require.NoError(t, os.WriteFile(path, []byte(policyReply), 0o644))

	e := newEnv(t, newNetworkPolicySet(), "dev", "--file", path, "--yes")
	require.NoError(t, runNetworkPolicySet(e.ctx, testSession(api)))

	assert.Equal(t, []string{"POST /v1/sprites/dev/policy/network"}, api.requests)
	assert.JSONEq(t, policyReply, api.bodies[0], "every field of every rule is sent as written")
	assert.Contains(t, e.out.String(), "Set the network policy of sprite dev: 1 rule\n")

	e = newEnv(t, newNetworkPolicySet(), "dev", "--file", path, "--yes", "--json")
	require.NoError(t, runNetworkPolicySet(e.ctx, testSession(api)))
	assert.JSONEq(t, `{"rules":[{"include":"defaults"}]}`, e.out.String())
}

func TestNetworkPolicySetReportsTheRuleAtFault(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		writeJSONResponse(w, map[string]any{"error": "unknown_policy_key", "rule": 2, "key": "ports"})
	})

	path := filepath.Join(t.TempDir(), "policy.json")
	require.NoError(t, os.WriteFile(path, []byte(policyReply), 0o644))

	e := newEnv(t, newNetworkPolicySet(), "dev", "--file", path, "--yes")
	require.EqualError(t, runNetworkPolicySet(e.ctx, testSession(api)),
		`failed to set the network policy of sprite dev: unknown_policy_key (rules[2], key "ports")`)
}

func TestNetworkPolicySetFromStdinWithNoContentReply(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	e := newEnv(t, newNetworkPolicySet(), "dev", "--file", "-", "--yes", "--json")
	e.in.WriteString(`{"rules":[{"include":"defaults"}]}`)

	require.NoError(t, runNetworkPolicySet(e.ctx, testSession(api)))
	assert.JSONEq(t, `{"rules":[{"include":"defaults"}]}`, e.out.String())
}

// policyAPI answers GET with current and POST with what was sent.
func policyAPI(t *testing.T, current string) *fakeAPI {
	return newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(current))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func TestNetworkPolicySetConfirmsARestart(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "rules.json", `{"rules":[{"include":"defaults"}]}`)
	writeFile(t, dir, "empty.json", `{"rules":[]}`)
	rules, empty := filepath.Join(dir, "rules.json"), filepath.Join(dir, "empty.json")

	for _, tc := range []struct {
		name, current, file string
	}{
		{"first rules", `{"rules":[]}`, rules},
		{"remove all", policyReply, empty},
	} {
		t.Run(tc.name, func(t *testing.T) { testPolicySetConfirms(t, tc.current, tc.file) })
	}
}

func testPolicySetConfirms(t *testing.T, current, file string) {
	api := policyAPI(t, current)

	// Not interactive and no --yes: refuse before changing anything.
	e := newEnv(t, newNetworkPolicySet(), "dev", "--file", file)
	require.ErrorContains(t, runNetworkPolicySet(e.ctx, testSession(api)),
		"setting a network policy that restarts the sprite needs confirmation")
	assert.Equal(t, []string{"GET /v1/sprites/dev/policy/network"}, api.requests)

	answer(t, false)
	e = newEnv(t, newNetworkPolicySet(), "dev", "--file", file)
	require.NoError(t, runNetworkPolicySet(e.ctx, testSession(api)))
	assert.Contains(t, e.out.String(), "Cancelled.")
	assert.NotContains(t, api.requests, "POST /v1/sprites/dev/policy/network")

	answer(t, true)
	e = newEnv(t, newNetworkPolicySet(), "dev", "--file", file)
	require.NoError(t, runNetworkPolicySet(e.ctx, testSession(api)))
	assert.Equal(t, "POST /v1/sprites/dev/policy/network", api.requests[len(api.requests)-1])
}

func TestNetworkPolicySetInPlaceDoesNotAsk(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "rules.json", `{"rules":[{"include":"defaults"}]}`)
	path := filepath.Join(dir, "rules.json")
	api := policyAPI(t, policyReply)

	// Replacing rules with rules applies in place: no prompt, so this
	// non-interactive run goes ahead without --yes.
	e := newEnv(t, newNetworkPolicySet(), "dev", "--file", path)
	require.NoError(t, runNetworkPolicySet(e.ctx, testSession(api)))
	assert.Equal(t, []string{"GET /v1/sprites/dev/policy/network", "POST /v1/sprites/dev/policy/network"}, api.requests)
}

func TestNetworkPolicySetValidation(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "array.json", `[]`)
	writeFile(t, dir, "norules.json", `{"policy":[]}`)

	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "--file is required"},
		{[]string{"--file", filepath.Join(dir, "missing.json")}, "failed to read"},
		{[]string{"--file", filepath.Join(dir, "array.json")}, "failed to parse"},
		{[]string{"--file", filepath.Join(dir, "norules.json")}, `must hold a JSON object with "rules"`},
	} {
		e := newEnv(t, newNetworkPolicySet(), append([]string{"dev"}, tc.args...)...)
		require.ErrorContains(t, runNetworkPolicySet(e.ctx, &session{}), tc.want, tc.args)
	}
}

func TestNetworkPolicyReset(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, map[string]any{"ok": true})
	}))

	e := newEnv(t, newNetworkPolicyReset(), "dev", "--yes", "--json")
	require.NoError(t, runNetworkPolicyReset(e.ctx, testSession(api)))

	assert.Equal(t, []string{"GET /v1/sprites/dev", "DELETE /v1/sprites/dev/policy/network"}, api.requests)
	assert.JSONEq(t, `{"sprite":"dev","reset":true}`, e.out.String())
}

func TestNetworkPolicyResetNeedsConfirmation(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
	}))

	e := newEnv(t, newNetworkPolicyReset(), "dev")
	require.ErrorContains(t, runNetworkPolicyReset(e.ctx, testSession(api)), "resetting a network policy needs confirmation")

	answer(t, false)
	e = newEnv(t, newNetworkPolicyReset(), "dev")
	require.NoError(t, runNetworkPolicyReset(e.ctx, testSession(api)))
	assert.Contains(t, e.out.String(), "Cancelled.")
}

func TestNetworkPolicyResetRefusesSprites1(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_1", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
	}))

	e := newEnv(t, newNetworkPolicyReset(), "dev", "--yes")
	require.ErrorContains(t, runNetworkPolicyReset(e.ctx, testSession(api)), "which runs on Sprites 1")
}
