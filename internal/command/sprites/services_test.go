package sprites

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const servicesReply = `{"data":{
	"web":{"description":"the app","desired_state":"running","restart":"always","endpoint":{"port":8080,"protocol":"http"},"process":{"argv":["bin/server","--port","8080"]}},
	"db":{"desired_state":"stopped","restart":"on-failure","endpoint":null,"process":{"shell":"postgres -D /data"}}
}}`

func TestServicesList(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(servicesReply))
	}))

	e := newEnv(t, newServicesList(), "dev")
	require.NoError(t, runServicesList(e.ctx, testSession(api)))

	assert.Equal(t, "GET /v1/sprites/dev/services", api.requests[1])

	out := e.out.String()
	assert.Contains(t, out, "8080/http")
	assert.Contains(t, out, "bin/server --port 8080")
	assert.Contains(t, out, "postgres -D /data")
	assert.Less(t, strings.Index(out, "postgres"), strings.Index(out, "bin/server"), "services are sorted by name")
}

func TestServicesListJSON(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, map[string]any{"data": map[string]any{}})
	}))

	e := newEnv(t, newServicesList(), "dev", "--json")
	require.NoError(t, runServicesList(e.ctx, testSession(api)))
	assert.JSONEq(t, `{"sprite":"dev","services":{}}`, e.out.String())
}

func TestServicesStatus(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, map[string]any{"data": map[string]any{
			"desired_state": "running",
			"restart":       "always",
			"process":       map[string]any{"argv": []string{"bin/server"}},
			"runtime": map[string]any{
				"running": false, "error": "vm_not_running", "desired_state": "running", "restart": "always",
				"circuit_open": nil, "last_exit_status": nil, "restart_backoff_ms": 1000,
			},
		}})
	}))

	// The sprite comes from --sprite, the service from the only argument.
	e := newEnv(t, newServicesStatus(), "--sprite", "dev", "web")
	require.NoError(t, runServicesStatus(e.ctx, testSession(api)))

	assert.Equal(t, "GET /v1/sprites/dev/services/web", api.requests[1])
	out := e.out.String()
	assert.Contains(t, out, "Running:             no\n")
	assert.Contains(t, out, "Error:               vm_not_running\n")
	assert.Contains(t, out, "Command:             bin/server\n")
	assert.Contains(t, out, "Restart backoff ms:  1000\n")
	assert.NotContains(t, out, "<nil>", "empty runtime values are left out")
	assert.Equal(t, 1, strings.Count(out, "Restart:"), "the definition's restart policy is shown once")
}

func TestServicesStatusShowsRuntimeDesiredState(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, map[string]any{"data": map[string]any{
			"desired_state": "running",
			"runtime":       map[string]any{"running": false, "desired_state": "stopped"},
		}})
	}))

	// After 'services stop' the definition still says running; the runtime
	// is what the service is meant to be doing now.
	e := newEnv(t, newServicesStatus(), "dev", "web")
	require.NoError(t, runServicesStatus(e.ctx, testSession(api)))

	out := e.out.String()
	assert.Contains(t, out, "Desired state:       stopped\n")
	assert.Equal(t, 1, strings.Count(out, "Desired state:"))
}

func TestServicesStatusJSON(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, map[string]any{"data": map[string]any{"runtime": map[string]any{"running": true}}})
	}))

	// Two arguments: the sprite, then the service.
	e := newEnv(t, newServicesStatus(), "dev", "web", "--json")
	require.NoError(t, runServicesStatus(e.ctx, testSession(api)))
	assert.JSONEq(t, `{"sprite":"dev","service":"web","data":{"runtime":{"running":true}}}`, e.out.String())
}

func TestServiceControlStreamsResult(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		ndjsonReply(w, `{"type":"service","id":"default/dev","name":"web","action":"restart","result":{"ok":true}}`)
	}))

	e := newEnv(t, newServiceControl("restart", "Restart a service", "Restarted"), "dev", "web")
	require.NoError(t, runServiceControl(e.ctx, testSession(api), "restart", "Restarted"))

	assert.Equal(t, "POST /v1/sprites/dev/services/web/restart", api.requests[1])
	assert.Contains(t, e.out.String(), "Restarted service web on sprite dev")

	e = newEnv(t, newServiceControl("restart", "Restart a service", "Restarted"), "dev", "web", "--json")
	require.NoError(t, runServiceControl(e.ctx, testSession(api), "restart", "Restarted"))
	assert.JSONEq(t, `{"sprite":"dev","service":"web","action":"restart","result":{"ok":true}}`, e.out.String())
}

func TestServiceControlErrors(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		ndjsonReply(w, `{"type":"error","error":{"code":"service_not_found","message":"no service named web"}}`)
	}))

	e := newEnv(t, newServiceControl("stop", "Stop a service", "Stopped"), "dev", "web")
	require.EqualError(t, runServiceControl(e.ctx, testSession(api), "stop", "Stopped"),
		"failed to stop service web: no service named web (service_not_found)")
}

func TestServicesLogs(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		ndjsonReply(w,
			`{"type":"log","at_ms":1000,"data":"ready","service":"web"}`,
			`{"type":"logs_status","status":"complete"}`,
		)
	}))

	e := newEnv(t, newServicesLogs(), "dev", "web", "--no-tail")
	require.NoError(t, runServicesLogs(e.ctx, testSession(api)))

	assert.Equal(t, "GET /v1/sprites/dev/services/web/logs", api.requests[1])
	assert.Equal(t, "1970-01-01T00:00:01Z [web] ready\n", e.out.String())
}

func TestServicesRefuseSprites1(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_1", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
	}))

	e := newEnv(t, newServicesList(), "dev")
	require.ErrorContains(t, runServicesList(e.ctx, testSession(api)), "which runs on Sprites 1")

	e = newEnv(t, newServicesStatus(), "dev", "web")
	require.ErrorContains(t, runServicesStatus(e.ctx, testSession(api)), "which runs on Sprites 1")

	e = newEnv(t, newServiceControl("stop", "Stop a service", "Stopped"), "dev", "web")
	require.ErrorContains(t, runServiceControl(e.ctx, testSession(api), "stop", "Stopped"), "which runs on Sprites 1")

	e = newEnv(t, newServicesLogs(), "dev", "web")
	require.ErrorContains(t, runServicesLogs(e.ctx, testSession(api)), "which runs on Sprites 1")
}
