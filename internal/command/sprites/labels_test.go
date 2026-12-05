package sprites

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// labelsAPI answers for sprites a, b (in the default cluster) and legacy (no
// cluster, as on Sprites 1). Others are not found.
func labelsAPI(t *testing.T) *fakeAPI {
	return newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sprites/a":
			writeJSONResponse(w, map[string]any{"name": "a", "cluster_id": "default", "labels": []string{"x"}})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sprites/b":
			writeJSONResponse(w, map[string]any{"name": "b", "cluster_id": "default"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sprites/legacy":
			writeJSONResponse(w, map[string]any{"name": "legacy", "backend": "sprites_1", "labels": []string{"keep", "env:dev"}})
		case r.Method == http.MethodPut && r.URL.Path == "/v1/clusters/default/sprites/a":
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = w.Write([]byte(`{"type":"sprite","name":"a","labels":["x","env:dev"]}` + "\n"))
		case r.Method == http.MethodPut && r.URL.Path == "/v1/clusters/default/sprites/b":
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = w.Write([]byte(`{"type":"error","id":"b","reason":"control_plane_unavailable"}` + "\n"))
		case r.Method == http.MethodPut && r.URL.Path == "/v1/sprites/legacy":
			writeJSONResponse(w, map[string]any{"name": "legacy"})
		default:
			w.WriteHeader(http.StatusNotFound)
			writeJSONResponse(w, map[string]any{"error": "not_found", "message": "sprite not found"})
		}
	})
}

func TestLabelsAddReportsEachSprite(t *testing.T) {
	api := labelsAPI(t)

	e := newEnv(t, newLabelsChange("add", "Add"), "env:dev", "a", "ghost", "b", "a")
	err := runLabels(e.ctx, testSession(api), "add")
	require.EqualError(t, err, "failed to add label env:dev on 2 of 3 sprites")

	assert.Equal(t, []string{
		"GET /v1/sprites/a",
		"PUT /v1/clusters/default/sprites/a",
		"GET /v1/sprites/ghost",
		"GET /v1/sprites/b",
		"PUT /v1/clusters/default/sprites/b",
	}, api.requests, "each sprite once, in order, and the rest go on after a failure")
	assert.JSONEq(t, `{"add_labels":["env:dev"]}`, api.bodies[1])

	out := e.out.String()
	assert.Contains(t, out, "a: labels x, env:dev")
	assert.Contains(t, out, "ghost: sprite not found")
	assert.Contains(t, out, "b: control plane unavailable")
}

func TestLabelsRemoveJSON(t *testing.T) {
	api := labelsAPI(t)

	e := newEnv(t, newLabelsChange("remove", "Remove"), "env:dev", "a", "legacy", "--json")
	require.NoError(t, runLabels(e.ctx, testSession(api), "remove"))

	assert.JSONEq(t, `{"remove_labels":["env:dev"]}`, api.bodies[1])
	// A sprite outside a cluster takes its whole new list of labels.
	assert.Equal(t, "PUT /v1/sprites/legacy", api.requests[3])
	assert.JSONEq(t, `{"labels":["keep"]}`, api.bodies[3])

	assert.JSONEq(t, `[
		{"sprite":"a","ok":true,"labels":["x","env:dev"]},
		{"sprite":"legacy","ok":true,"labels":["keep"]}
	]`, e.out.String())
}

func TestLabelsJSONStillFailsWhenOneFails(t *testing.T) {
	api := labelsAPI(t)

	e := newEnv(t, newLabelsChange("add", "Add"), "l", "ghost", "--json")
	require.Error(t, runLabels(e.ctx, testSession(api), "add"))
	assert.JSONEq(t, `[{"sprite":"ghost","ok":false,"error":"sprite not found"}]`, e.out.String())
}
