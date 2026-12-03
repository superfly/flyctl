package sprites

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const discoveryReply = `{"data":{
  "sprite":{"name":"dev","status":"running","ref":"default/dev","cluster_id":"default","labels":["web"],
    "services":{"http":{"port":8080,"protocol":"http","internal_url":"http://http--dev--default.sprite.internal","exposure":"authenticated","grants":[]}}},
  "service_grants":[{"id":"g1","scope":"org","service_name":"db","source":{"labels_all":["web"]},"target":{"labels_all":["db"]},
    "destinations":[{"name":"pg-1","cluster_id":"default","status":"warm"}],"destinations_truncated":false}],
  "service_grants_truncated":false}}`

const grantsReply = `{"data":{"source":[],"target":[
  {"id":"g2","scope":"cluster","service_name":"http","source_ref":"planner","target_ref":"dev/http"},
  {"id":"g3","scope":"org","service_name":"http","source":{"labels_all":["ops"]},"target":{"labels_all":["web"]}}]}}`

const connectionsReply = `{"connections":[
  {"id":"c1","provider":"github","provider_account_name":"acme","connection_type":"oauth","access_policy":{"sprite_labels":["web"]}},
  {"id":"c2","provider":"slack","provider_account_name":"","connection_type":"oauth","access_policy":{}},
  {"id":"c3","provider":"openrouter","provider_account_name":"Router","connection_type":"provisioned","access_policy":{"name_prefix":"prod-"}}]}`

func reachAPI(t *testing.T, backend string) *fakeAPI {
	return newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/v1/sprites/dev":
			writeJSONResponse(w, map[string]any{
				"id": "sprite-dev", "name": "dev", "organization": "acme", "status": "running",
				"labels": []string{"web"}, "backend": backend,
			})
		case "/v1/sprites/dev/discovery":
			_, _ = w.Write([]byte(discoveryReply))
		case "/v1/sprites/dev/service-grants":
			_, _ = w.Write([]byte(grantsReply))
		case "/v1/oauth/connections":
			_, _ = w.Write([]byte(connectionsReply))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not_found"}`))
		}
	})
}

func TestInfoShowsReach(t *testing.T) {
	api := reachAPI(t, "")

	e := newEnv(t, newInfo(), "dev")
	require.NoError(t, runInfo(e.ctx, testSession(api)))

	assert.Equal(t, []string{
		"GET /v1/sprites/dev",
		"GET /v1/sprites/dev",
		"GET /v1/sprites/dev/discovery",
		"GET /v1/sprites/dev/service-grants",
		"GET /v1/oauth/connections",
	}, api.requests)

	out := e.out.String()
	for _, want := range []string{
		"Services reachable from other sprites:",
		"http           8080/http  http://http--dev--default.sprite.internal  (authenticated)",
		"May call (outbound service grants):",
		"db             on pg-1  (org grant g1)",
		"May be called by (inbound service grants):",
		"http           from planner  (cluster grant g2)",
		"http           from labels ops  (org grant g3)",
		"Connectors:",
		"acme                 github         allowed",
		"Router               openrouter     denied: sprite name must start with 'prod-'",
		"slack                slack          denied: no access policy configured",
	} {
		assert.Contains(t, out, want)
	}

	assert.Empty(t, e.errOut.String())
}

func TestInfoJSONIncludesReach(t *testing.T) {
	api := reachAPI(t, "")

	e := newEnv(t, newInfo(), "dev", "--json")
	require.NoError(t, runInfo(e.ctx, testSession(api)))

	var got struct {
		Name          string          `json:"name"`
		Discovery     json.RawMessage `json:"discovery"`
		ServiceGrants json.RawMessage `json:"service_grants"`
		Connectors    []map[string]any
	}
	require.NoError(t, json.Unmarshal(e.out.Bytes(), &got))

	assert.Equal(t, "dev", got.Name)

	var discovery struct {
		Data json.RawMessage `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(discoveryReply), &discovery))
	assert.JSONEq(t, string(discovery.Data), string(got.Discovery))

	var grants struct {
		Data json.RawMessage `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(grantsReply), &grants))
	assert.JSONEq(t, string(grants.Data), string(got.ServiceGrants))

	require.Len(t, got.Connectors, 3)
	assert.Equal(t, map[string]any{
		"id": "c1", "name": "acme", "provider": "github", "connection_type": "oauth",
		"allowed": true, "access_reason": "This sprite is allowed by the connection's access policy.",
	}, got.Connectors[0])
}

func TestInfoSkipsReachOnSprites1(t *testing.T) {
	api := reachAPI(t, "sprites_1")

	e := newEnv(t, newInfo(), "dev")
	require.NoError(t, runInfo(e.ctx, testSession(api)))

	// Those paths would reach into a Sprites 1 sprite and wake it.
	assert.Equal(t, []string{"GET /v1/sprites/dev", "GET /v1/sprites/dev"}, api.requests)
	assert.NotContains(t, e.out.String(), "Connectors:")
}

func TestInfoWarnsWhenReachFails(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/sprites/dev":
			writeJSONResponse(w, map[string]any{"name": "dev", "status": "running"})
		case "/v1/sprites/dev/discovery":
			w.WriteHeader(http.StatusServiceUnavailable)
			writeJSONResponse(w, map[string]any{"error": "control_plane_unavailable"})
		default:
			// Absent or forbidden parts are left out quietly.
			w.WriteHeader(http.StatusForbidden)
			writeJSONResponse(w, map[string]any{"error": "forbidden"})
		}
	})

	e := newEnv(t, newInfo(), "dev")
	require.NoError(t, runInfo(e.ctx, testSession(api)))
	assert.Contains(t, e.errOut.String(), "Warning: failed to read discovery")
	assert.NotContains(t, e.errOut.String(), "service grants")
	assert.NotContains(t, e.errOut.String(), "connectors")
	assert.Contains(t, e.out.String(), "Name:            dev")
}

func TestConnectorAccess(t *testing.T) {
	for _, tc := range []struct {
		policy  string
		allowed bool
		reason  string
	}{
		{`null`, false, "no access policy configured"},
		{`{}`, false, "no access policy configured"},
		{`{"allowed_endpoints":["/x"]}`, false, "no access policy configured"},
		{`{"allow_all":true}`, true, "allowed"},
		{`{"sprite_labels":["web","db"]}`, false, "missing required labels: db"},
		{`{"sprite_labels":["web"],"name_prefix":"de"}`, true, "allowed"},
		{`{"name_prefix":"prod-"}`, false, "must start with 'prod-'"},
	} {
		var policy map[string]any
		require.NoError(t, json.Unmarshal([]byte(tc.policy), &policy))

		allowed, reason := connectorAccess(policy, "dev", []string{"web"})
		assert.Equal(t, tc.allowed, allowed, tc.policy)
		assert.Contains(t, reason, tc.reason, tc.policy)
	}
}
