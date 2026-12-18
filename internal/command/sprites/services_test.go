package sprites

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// servicesReply is the services list as the API's 2026-12-01 version
// answers it. The default http service has an endpoint and no process.
const servicesReply = `{"data":{
	"http":{"endpoint":{"port":8080,"protocol":"http"},"public_url":"https://http--dev--default--acme.sprites.app","exposure":"authenticated"},
	"web":{"description":"the app","desired_state":"running","restart":"always","endpoint":{"port":3000,"protocol":"http"},"process":{"argv":["bin/server","--port","3000"]},"public_url":"https://web--dev--default--acme.sprites.app"},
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
	assert.Equal(t, sprites2APIVersion, api.versions[1], "the list asks for the Sprites 2 shape")

	out := e.out.String()
	assert.Contains(t, out, "8080/http")
	assert.Contains(t, out, "https://http--dev--default--acme.sprites.app", "an endpoint-only service is listed with its URL")
	assert.Contains(t, out, "https://web--dev--default--acme.sprites.app")
	assert.Contains(t, out, "bin/server --port 3000")
	assert.Contains(t, out, "postgres -D /data")
	assert.Less(t, strings.Index(out, "postgres"), strings.Index(out, "bin/server"), "services are sorted by name")
}

// TestServicesSendAPIVersion checks that every services command, and logs
// with --service, asks for the Sprites 2 shapes once the sprite is known to
// be on Sprites 2, and that looking up its backend does not.
func TestServicesSendAPIVersion(t *testing.T) {
	cases := []struct {
		name  string
		cmd   *cobra.Command
		args  []string
		run   func(context.Context, *session) error
		reply string
	}{
		{"list", newServicesList(), []string{"dev"}, runServicesList, servicesReply},
		{"status", newServicesStatus(), []string{"dev", "web"}, runServicesStatus, `{"data":{}}`},
		{"start", newServiceControl("start", "Start a service", "Started"), []string{"dev", "web"},
			func(ctx context.Context, s *session) error { return runServiceControl(ctx, s, "start", "Started") },
			`{"type":"service","name":"web","action":"start","result":{"ok":true}}`},
		{"register", newServicesRegister(), []string{"dev", "worker", "--cmd", "bin/worker"}, runServicesRegister,
			`{"type":"sprite","services":{"worker":{}}}`},
		{"unregister", newServicesUnregister(), []string{"dev", "worker", "--yes"}, runServicesUnregister, ""},
		{"logs", newServicesLogs(), []string{"dev", "web", "--no-tail"}, runServicesLogs,
			`{"type":"logs_status","status":"complete"}`},
		{"sprite logs", newLogs(), []string{"dev", "--service", "web", "--no-tail"}, runLogs, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/v1/sprites/dev/services":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(servicesReply))
				case r.Method == http.MethodDelete:
					w.WriteHeader(http.StatusNoContent)
				case tc.reply == "":
					ndjsonReply(w, `{"type":"logs_status","status":"complete"}`)
				default:
					ndjsonReply(w, tc.reply)
				}
			}))

			e := newEnv(t, tc.cmd, tc.args...)
			require.NoError(t, tc.run(e.ctx, testSession(api)))

			require.Greater(t, len(api.requests), 1)
			assert.Equal(t, "GET /v1/sprites/dev", api.requests[0])
			assert.Empty(t, api.versions[0], "the backend lookup is unversioned")
			for i := 1; i < len(api.requests); i++ {
				assert.Equal(t, sprites2APIVersion, api.versions[i], api.requests[i])
			}
		})
	}
}

func TestServicesListShortensLongCommands(t *testing.T) {
	script := "/bin/sh -lc echo " + strings.Repeat("aWRsZT0w", 50) + " | base64 -d | /bin/sh"
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, map[string]any{"data": map[string]any{
			"awake": map[string]any{"desired_state": "running", "process": map[string]any{"shell": script}},
		}})
	}))

	e := newEnv(t, newServicesList(), "dev")
	require.NoError(t, runServicesList(e.ctx, testSession(api)))

	out := e.out.String()
	assert.NotContains(t, out, script)
	assert.Contains(t, out, shorten(script, listCommandWidth))
	assert.Equal(t, listCommandWidth, len([]rune(shorten(script, listCommandWidth))))
	assert.Equal(t, "bin/server", shorten("bin/server", listCommandWidth), "a short command is left alone")
}

func TestServicesStatusEndpointOnly(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, map[string]any{"data": map[string]any{
			"desired_state": "running",
			"restart":       "always",
			"endpoint":      map[string]any{"port": 8080, "protocol": "http"},
			"public_url":    "https://http--dev--default--acme.sprites.app",
			"runtime":       map[string]any{"running": false, "status": "stopped", "restart_count": 0},
		}})
	}))

	// The default http service has an endpoint and no process; calling it
	// stopped reads as a broken service.
	e := newEnv(t, newServicesStatus(), "dev", "http")
	require.NoError(t, runServicesStatus(e.ctx, testSession(api)))

	out := e.out.String()
	assert.Contains(t, out, "Process:             none (serves whatever listens on port 8080)\n")
	assert.Contains(t, out, "Public URL:          https://http--dev--default--acme.sprites.app\n")
	assert.NotContains(t, out, "Running:")
	assert.NotContains(t, out, "stopped")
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

	// A Sprites 1 sprite only gets the backend lookups, which are unversioned.
	assert.Equal(t, []string{"", "", "", ""}, api.versions)
}
