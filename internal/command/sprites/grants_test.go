package sprites

import (
	"bytes"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	labelGrant = `{"id":"workers-to-api","scope":"org","service_name":"api","description":"Workers call the API",
		"source":{"labels_all":["worker"]},"target":{"labels_all":["backend","prod"]}}`
	refGrant = `{"id":"web-to-db","scope":"org","service_name":"postgres","description":null,
		"source":{"labels_all":["sprite.cluster:default","sprite.sprite:web"]},
		"target":{"labels_all":["sprite.sprite:db","sprite.cluster:default"]}}`
	managedGrant = `{"id":"url-public-abc","scope":"org","service_name":"http","description":"Public URL access for default/web",
		"source":{"labels_all":["sprite_public_internet"]},"target":{"labels_all":["sprite.cluster:default","sprite.sprite:web"]},
		"target_ref":"default/web/http"}`
)

func TestGrantsList(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		// Two pages: the command follows next_page_token.
		if r.URL.Query().Get("page_token") == "" {
			_, _ = w.Write([]byte(`{"data":[` + labelGrant + `,` + refGrant + `],"pagination":{"next_page_token":"b2Zmc2V0OjI"}}`))
			return
		}

		_, _ = w.Write([]byte(`{"data":[` + managedGrant + `],"pagination":{"next_page_token":null}}`))
	})

	e := newEnv(t, newGrantsList())
	require.NoError(t, runGrantsList(e.ctx, testSession(api)))

	assert.Equal(t, []string{"GET /v1/service-grants", "GET /v1/service-grants?page_token=b2Zmc2V0OjI"}, api.requests)

	out := e.out.String()
	assert.Contains(t, out, "labels worker")
	assert.Contains(t, out, "labels backend,prod")
	assert.Contains(t, out, "web-to-db")
	assert.Contains(t, out, "db/postgres", "a selector of one sprite's system labels reads as the sprite")
	assert.Contains(t, out, "public internet")
	assert.Contains(t, out, "web/http")
	assert.Contains(t, out, "yes", "the public URL switch is marked managed")

	e = newEnv(t, newGrantsList(), "--json")
	require.NoError(t, runGrantsList(e.ctx, testSession(api)))
	assert.JSONEq(t, `{"grants":[`+labelGrant+`,`+refGrant+`,`+managedGrant+`]}`, e.out.String())
}

func TestGrantsListFilters(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, map[string]any{"data": []any{}, "pagination": map[string]any{}})
	})

	e := newEnv(t, newGrantsList(), "--service", "api", "--source-label", "a", "--source-label", "b", "--target-label", "c", "--query", "work")
	require.NoError(t, runGrantsList(e.ctx, testSession(api)))

	assert.Equal(t, []string{"GET /v1/service-grants?q=work&service_name=api&source_labels=a%2Cb&target_labels=c"}, api.requests)
	assert.Equal(t, "No service grants found in organization acme\n", e.out.String())
}

func TestGrantsGetFindsTheService(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path == "/v1/service-grants" {
			// q matches IDs that contain the text, so the command keeps the
			// exact one.
			other := `{"id":"web-to-db-2","service_name":"redis","source":{"labels_all":["x"]},"target":{"labels_all":["y"]}}`
			_, _ = w.Write([]byte(`{"data":[` + refGrant + `,` + other + `],"pagination":{}}`))
			return
		}

		_, _ = w.Write([]byte(`{"data":` + refGrant + `}`))
	})

	e := newEnv(t, newGrantsGet(), "web-to-db")
	require.NoError(t, runGrantsGet(e.ctx, testSession(api)))

	assert.Equal(t, []string{"GET /v1/service-grants?q=web-to-db", "GET /v1/service-grants/postgres/web-to-db"}, api.requests)

	out := e.out.String()
	assert.Contains(t, out, "Source:        web\n")
	assert.Contains(t, out, "Target:        db/postgres\n")
	assert.NotContains(t, out, "Managed")
}

func TestGrantsGetWithService(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":` + managedGrant + `}`))
	})

	e := newEnv(t, newGrantsGet(), "url-public-abc", "--service", "http")
	require.NoError(t, runGrantsGet(e.ctx, testSession(api)))

	assert.Equal(t, []string{"GET /v1/service-grants/http/url-public-abc"}, api.requests)
	assert.Contains(t, e.out.String(), "Managed:       yes")

	e = newEnv(t, newGrantsGet(), "url-public-abc", "--service", "http", "--json")
	require.NoError(t, runGrantsGet(e.ctx, testSession(api)))
	assert.JSONEq(t, managedGrant, e.out.String())
}

func TestGrantsGetAmbiguousOrMissing(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"g","service_name":"web"},{"id":"g","service_name":"api"}],"pagination":{}}`))
	})

	e := newEnv(t, newGrantsGet(), "g")
	require.EqualError(t, runGrantsGet(e.ctx, testSession(api)), "services api, web each have a grant g: pass --service to pick one")

	e = newEnv(t, newGrantsGet(), "h")
	require.EqualError(t, runGrantsGet(e.ctx, testSession(api)), "no service grant h found in organization acme")
}

// grantStreamAPI answers grant changes with an NDJSON event of type event.
func grantStreamAPI(t *testing.T, event, grant string) *fakeAPI {
	return newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[` + grant + `],"pagination":{}}`))
			return
		}

		var line bytes.Buffer
		if err := json.Compact(&line, []byte(`{"type":"`+event+`",`+grant[1:])); err != nil {
			panic(err)
		}

		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write(append(line.Bytes(), '\n'))
	})
}

func TestGrantsCreateBodies(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		body string
	}{
		{
			"labels",
			[]string{"workers-to-api", "--service", "api", "--source-label", "worker", "--target-label", "backend", "--target-label", "prod", "--description", "Workers call the API"},
			`{"id":"workers-to-api","scope":"org","service_name":"api","description":"Workers call the API",
				"source":{"labels_all":["worker"]},"target":{"labels_all":["backend","prod"]}}`,
		},
		{
			"sprites by name",
			[]string{"web-to-db", "--source", "web", "--target", "db/postgres"},
			`{"id":"web-to-db","scope":"org","service_name":"postgres",
				"source":{"labels_all":["sprite.cluster:default","sprite.sprite:web"]},
				"target":{"labels_all":["sprite.cluster:default","sprite.sprite:db"]}}`,
		},
		{
			"public",
			[]string{"public-dash", "--service", "dashboard", "--source-label", "sprite_public_internet", "--target-label", "public-dashboard"},
			`{"id":"public-dash","scope":"org","service_name":"dashboard",
				"source":{"labels_all":["sprite_public_internet"]},"target":{"labels_all":["public-dashboard"]}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := grantStreamAPI(t, "service_grant", refGrant)

			e := newEnv(t, newGrantsPut("create"), tc.args...)
			require.NoError(t, runGrantsPut(e.ctx, testSession(api), "create"))

			assert.Equal(t, []string{"POST /v1/service-grants"}, api.requests)
			assert.JSONEq(t, tc.body, api.bodies[0])
			assert.Contains(t, e.out.String(), "Created service grant web-to-db for service postgres\n")
			assert.Contains(t, e.out.String(), "Target:        db/postgres\n")
		})
	}
}

func TestGrantsCreateFromFile(t *testing.T) {
	api := grantStreamAPI(t, "service_grant", labelGrant)

	dir := t.TempDir()
	writeFile(t, dir, "g.json", `{"service_name":"api","source":{"labels_all":["worker"]},"target":{"labels_all":["backend"]}}`)

	e := newEnv(t, newGrantsPut("create"), "workers-to-api", "-f", filepath.Join(dir, "g.json"), "--json")
	require.NoError(t, runGrantsPut(e.ctx, testSession(api), "create"))

	assert.JSONEq(t, `{"id":"workers-to-api","scope":"org","service_name":"api","source":{"labels_all":["worker"]},"target":{"labels_all":["backend"]}}`, api.bodies[0])
	assert.JSONEq(t, labelGrant, e.out.String(), "--json prints the grant without the event type")
}

func TestGrantsPutValidation(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
	})

	dir := t.TempDir()
	writeFile(t, dir, "g.json", `{"service_name":"web"}`)

	for _, tc := range []struct {
		action string
		args   []string
		want   string
	}{
		{"create", []string{"g", "--source-label", "a"}, "name the grant's service with --service or --target"},
		{"create", []string{"g", "--service", "web", "--source", "a", "--source-label", "b"}, "pass --source or --source-label, not both"},
		{"create", []string{"g", "--service", "web", "--target", "a/web", "--target-label", "b"}, "pass --target or --target-label, not both"},
		{"create", []string{"g", "--target", "db"}, "as SPRITE/SERVICE"},
		{"create", []string{"g", "--target", "c/db/web"}, "as SPRITE/SERVICE"},
		{"create", []string{"g", "--source", "c/web", "--service", "web"}, "name one sprite"},
		{"create", []string{"g", "--service", "api", "--target", "db/web"}, "name different services"},
		{"create", []string{"g", "-f", filepath.Join(dir, "g.json"), "--source", "a"}, "--file replaces --source"},
		{"create", []string{"g", "-f", filepath.Join(dir, "g.json"), "--service", "api"}, "differ"},
		{"update", []string{"g", "--service", "web"}, "nothing to change"},
		{"update", []string{"url-public-abc", "--description", "x"}, "cannot update service grant url-public-abc: it is managed by a sprite's public URL settings"},
	} {
		e := newEnv(t, newGrantsPut(tc.action), tc.args...)
		require.ErrorContains(t, runGrantsPut(e.ctx, testSession(api), tc.action), tc.want, tc.args)
	}
}

func TestGrantsUpdate(t *testing.T) {
	api := grantStreamAPI(t, "service_grant", labelGrant)

	// Without --service, the grant's service is looked up by its ID.
	e := newEnv(t, newGrantsPut("update"), "workers-to-api", "--description", "", "--source", "web")
	require.NoError(t, runGrantsPut(e.ctx, testSession(api), "update"))

	assert.Equal(t, []string{"GET /v1/service-grants?q=workers-to-api", "PATCH /v1/service-grants/api/workers-to-api"}, api.requests)
	assert.JSONEq(t, `{"scope":"org","description":"","source":{"labels_all":["sprite.cluster:default","sprite.sprite:web"]}}`, api.bodies[1])
	assert.Contains(t, e.out.String(), "Updated service grant workers-to-api for service api\n")
}

func TestGrantsUpdateReportsStreamErrors(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte(`{"type":"error","error":{"code":"service_name_immutable","message":"A grant's service cannot change."}}` + "\n"))
	})

	e := newEnv(t, newGrantsPut("update"), "g", "--service", "web", "--target", "db/web")
	require.EqualError(t, runGrantsPut(e.ctx, testSession(api), "update"),
		"failed to update service grant g: A grant's service cannot change. (service_name_immutable)")
	assert.Equal(t, []string{"PATCH /v1/service-grants/web/g"}, api.requests)
}

func TestGrantsDelete(t *testing.T) {
	api := grantStreamAPI(t, "service_grant_deleted", labelGrant)

	e := newEnv(t, newGrantsDelete(), "workers-to-api", "--service", "api", "--yes")
	require.NoError(t, runGrantsDelete(e.ctx, testSession(api)))

	assert.Equal(t, []string{"DELETE /v1/service-grants/api/workers-to-api"}, api.requests)
	assert.Equal(t, "✓ Deleted service grant workers-to-api for service api\n", e.out.String())
}

func TestGrantsDeleteNeedsConfirmation(t *testing.T) {
	api := grantStreamAPI(t, "service_grant_deleted", labelGrant)

	e := newEnv(t, newGrantsDelete(), "workers-to-api", "--service", "api")
	require.ErrorContains(t, runGrantsDelete(e.ctx, testSession(api)), "deleting a service grant needs confirmation")

	answer(t, false)
	e = newEnv(t, newGrantsDelete(), "workers-to-api", "--service", "api")
	require.NoError(t, runGrantsDelete(e.ctx, testSession(api)))
	assert.Contains(t, e.out.String(), "Cancelled.")
	assert.Empty(t, api.requests)
}

func TestGrantsDeleteRefusesManaged(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
	})

	e := newEnv(t, newGrantsDelete(), "url-public-abc", "--yes")
	require.ErrorContains(t, runGrantsDelete(e.ctx, testSession(api)), "fly sprites config update --url-auth")
}
