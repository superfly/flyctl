package sprites

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// registeredReply answers a register request with the updated sprite, as
// the API does, and an unregister request as the API did before it answered
// those with 204.
func registeredReply(w http.ResponseWriter, r *http.Request) {
	ndjsonReply(w, `{"type":"sprite","name":"dev","services":{"web":{"endpoint":{"port":8000,"protocol":"http"},"restart":"always"}}}`)
}

// unregisteredReply answers a service's removal as the API does.
func unregisteredReply(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

func TestServicesRegisterFromFlags(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", registeredReply))

	e := newEnv(t, newServicesRegister(), "dev", "web",
		"--port", "8000", "--description", "the app", "--cwd", "/app",
		"--env", "A=1", "--env", "B=x,C=y", "--restart", "on-failure", "--state", "stopped",
		"--stop-signal", "INT", "--stop-grace", "3s", "--needs", "db,cache",
		"--", "python3", "-m", "http.server", "8000")
	require.NoError(t, runServicesRegister(e.ctx, testSession(api)))

	assert.Equal(t, []string{"GET /v1/sprites/dev", "PUT /v1/sprites/dev/services/web"}, api.requests)
	assert.JSONEq(t, `{
		"endpoint":{"port":8000,"protocol":"http"},
		"description":"the app",
		"process":{"argv":["python3","-m","http.server","8000"],"cwd":"/app","env":{"A":"1","B":"x,C=y"}},
		"restart":"on-failure",
		"desired_state":"stopped",
		"stop_signal":"INT",
		"stop_grace_ms":3000,
		"needs":["db","cache"]
	}`, api.bodies[1])
	assert.Contains(t, e.out.String(), "Registered service web on sprite dev")
}

func TestServicesRegisterShellCommand(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", registeredReply))

	// A lone argument is the service; the sprite comes from --sprite.
	e := newEnv(t, newServicesRegister(), "--sprite", "dev", "worker", "--cmd", "bin/worker --queue jobs")
	require.NoError(t, runServicesRegister(e.ctx, testSession(api)))

	assert.Equal(t, "PUT /v1/sprites/dev/services/worker", api.requests[1])
	assert.JSONEq(t, `{"process":{"shell":"bin/worker --queue jobs"}}`, api.bodies[1])
}

func TestServicesRegisterTCPEndpointOnly(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", registeredReply))

	e := newEnv(t, newServicesRegister(), "dev", "db", "--port", "5432", "--protocol", "tcp")
	require.NoError(t, runServicesRegister(e.ctx, testSession(api)))

	assert.JSONEq(t, `{"endpoint":{"port":5432,"protocol":"tcp"}}`, api.bodies[1])
}

func TestServicesRegisterJSON(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", registeredReply))

	e := newEnv(t, newServicesRegister(), "dev", "web", "--port", "8000", "--json")
	require.NoError(t, runServicesRegister(e.ctx, testSession(api)))

	assert.JSONEq(t, `{"sprite":"dev","service":"web","data":{"endpoint":{"port":8000,"protocol":"http"},"restart":"always"}}`, e.out.String())
}

func TestServicesRegisterFromFile(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", registeredReply))

	e := newEnv(t, newServicesRegister(), "dev", "web", "-f", "service.json")
	require.NoError(t, os.WriteFile(filepath.Join(e.workDir, "service.json"), []byte(`{"process":{"argv":["sleep","1000"]},"restart":"never"}`+"\n"), 0o600))
	require.NoError(t, runServicesRegister(e.ctx, testSession(api)))

	assert.Equal(t, "PUT /v1/sprites/dev/services/web", api.requests[1])
	assert.JSONEq(t, `{"process":{"argv":["sleep","1000"]},"restart":"never"}`, api.bodies[1])
}

func TestServicesRegisterFromStdin(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", registeredReply))

	e := newEnv(t, newServicesRegister(), "dev", "web", "-f", "-")
	e.in.WriteString(`{"endpoint":{"port":3000}}`)
	require.NoError(t, runServicesRegister(e.ctx, testSession(api)))

	assert.JSONEq(t, `{"endpoint":{"port":3000}}`, api.bodies[1])
}

func TestServicesRegisterRefusesBadInput(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"web", "-f", "-", "--port", "80"}, "-f cannot be combined with --port"},
		{[]string{"web", "-f", "-", "--", "true"}, "-f cannot be combined with a command after --"},
		{[]string{"web", "-f", "-"}, "expected a JSON object"},
		{[]string{"web"}, "nothing to register"},
		{[]string{"web", "--cmd", "x", "--", "y"}, "either with --cmd or after --"},
		{[]string{"web", "--cmd", "x", "--stop-grace", "30s"}, "invalid --stop-grace 30s"},
		{[]string{"web", "--port", "70000"}, "invalid --port 70000"},
		{[]string{"web", "--protocol", "tcp", "--cmd", "x"}, "--protocol needs --port"},
		{[]string{"web", "--port", "80", "--protocol", "udp"}, `invalid --protocol "udp"`},
		{[]string{"web", "--cmd", "x", "--restart", "sometimes"}, `invalid --restart "sometimes"`},
		{[]string{"web", "--cmd", "x", "--state", "paused"}, `invalid --state "paused"`},
		{[]string{"web", "--cwd", "/app"}, "--cwd and --env need a command"},
		{[]string{"web", "--cmd", "x", "--env", "NOVALUE"}, `invalid --env "NOVALUE"`},
	} {
		api := newFakeAPI(t, withBackend("sprites_2", registeredReply))

		e := newEnv(t, newServicesRegister(), append([]string{"--sprite", "dev"}, tc.args...)...)
		e.in.WriteString("[1]")

		err := runServicesRegister(e.ctx, testSession(api))
		require.Error(t, err, tc.args)
		assert.Contains(t, err.Error(), tc.want, tc.args)
		assert.Empty(t, api.requests, "nothing is sent for %v", tc.args)
	}
}

func TestServicesRegisterReportsAPIError(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		ndjsonReply(w, `{"type":"error","error":{"code":"invalid_service_stop_grace_ms","message":"Invalid service stop grace ms."}}`)
	}))

	e := newEnv(t, newServicesRegister(), "dev", "web", "-f", "-")
	e.in.WriteString(`{"process":{"argv":["x"]},"stop_grace_ms":30000}`)

	err := runServicesRegister(e.ctx, testSession(api))
	require.Error(t, err)
	assert.Equal(t, "failed to register service web: Invalid service stop grace ms. (invalid_service_stop_grace_ms)", err.Error())
}

func TestServicesRegisterRefusesSprites1(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_1", registeredReply))

	e := newEnv(t, newServicesRegister(), "dev", "web", "--port", "80")
	err := runServicesRegister(e.ctx, testSession(api))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "runs on Sprites 1")
	assert.Equal(t, []string{"GET /v1/sprites/dev"}, api.requests)
}

func TestServicesRegisterArgs(t *testing.T) {
	cmd := newServicesRegister()
	require.NoError(t, cmd.ParseFlags([]string{"dev", "web", "--", "a", "b", "c"}))
	require.NoError(t, cmd.Args(cmd, cmd.Flags().Args()))

	cmd = newServicesRegister()
	require.NoError(t, cmd.ParseFlags([]string{"dev", "web", "extra"}))
	assert.Error(t, cmd.Args(cmd, cmd.Flags().Args()), "a command needs --")

	cmd = newServicesRegister()
	require.NoError(t, cmd.ParseFlags([]string{"--", "a"}))
	assert.Error(t, cmd.Args(cmd, cmd.Flags().Args()), "the service name is required")
}

func TestServicesUnregister(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", unregisteredReply))

	e := newEnv(t, newServicesUnregister(), "dev", "worker", "--yes")
	require.NoError(t, runServicesUnregister(e.ctx, testSession(api)))

	assert.Equal(t, []string{"GET /v1/sprites/dev", "DELETE /v1/sprites/dev/services/worker"}, api.requests)
	assert.Contains(t, e.out.String(), "Unregistered service worker from sprite dev")
	assert.Empty(t, e.errOut.String())
}

func TestServicesUnregisterStreamedReply(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", registeredReply))

	e := newEnv(t, newServicesUnregister(), "dev", "worker", "--yes")
	require.NoError(t, runServicesUnregister(e.ctx, testSession(api)))
	assert.Contains(t, e.out.String(), "Unregistered service worker from sprite dev")
}

func TestServicesUnregisterHTTPRefused(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", registeredReply))

	e := newEnv(t, newServicesUnregister(), "dev", "http", "--yes")
	err := runServicesUnregister(e.ctx, testSession(api))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "routes the URL of sprite dev and cannot be unregistered")
	assert.Empty(t, api.requests)
}

func TestServicesUnregisterNeedsConfirmation(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", registeredReply))

	e := newEnv(t, newServicesUnregister(), "dev", "worker")
	err := runServicesUnregister(e.ctx, testSession(api))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "needs confirmation")
	assert.Equal(t, []string{"GET /v1/sprites/dev"}, api.requests, "nothing is removed")
}

func TestServicesUnregisterJSON(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", unregisteredReply))

	e := newEnv(t, newServicesUnregister(), "dev", "worker", "--yes", "--json")
	require.NoError(t, runServicesUnregister(e.ctx, testSession(api)))
	assert.JSONEq(t, `{"sprite":"dev","service":"worker","unregistered":true}`, e.out.String())
}
