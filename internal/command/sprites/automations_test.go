package sprites

import (
	"net/http"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const automationReply = `{"data":{
	"name":"nightly","enabled":true,"id":"a1",
	"when":{"type":"cron","expression":"0 3 * * *","timezone":"Europe/Paris"},
	"action":{"type":"exec","argv":["sh","-c","date >> /tmp/log"],"timeout":90,"after":"sleep_if_woken"},
	"next_runs":["2026-12-04T02:00:00Z","2026-12-05T02:00:00Z"],
	"last_triggered_at":"2026-12-03T02:00:00Z","last_finished_at":"2026-12-03T02:00:05Z","last_exit_code":3,"last_error":null
}}`

// automationAPI answers every automation request with automationReply, and
// a delete with no content, behind a Sprites 2 sprite lookup.
func automationAPI(t *testing.T) *fakeAPI {
	return newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		if r.URL.Path == "/v1/sprites/dev/automations" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[` + automationReply[len(`{"data":`):len(automationReply)-1] + `,
				{"name":"warm","enabled":false,"when":{"type":"cron","expression":"0 8 * * *"},"action":{"type":"wake"},"next_runs":[]}]}`))
			return
		}

		if r.URL.Path == "/v1/sprites/dev/automations/nightly/run" {
			w.WriteHeader(http.StatusAccepted)
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(automationReply))
	}))
}

func TestAutomationsList(t *testing.T) {
	api := automationAPI(t)

	e := newEnv(t, newAutomationsList(), "dev")
	require.NoError(t, runAutomationsList(e.ctx, testSession(api)))

	assert.Equal(t, []string{"GET /v1/sprites/dev", "GET /v1/sprites/dev/automations"}, api.requests)

	out := e.out.String()
	assert.Contains(t, out, "0 3 * * * (Europe/Paris)")
	assert.Contains(t, out, "exec: sh -c 'date >> /tmp/log'")
	assert.Contains(t, out, "2026-12-04T02:00:00Z")
	assert.Contains(t, out, "2026-12-03T02:00:05Z (exit 3)")
	assert.Contains(t, out, "paused")
	assert.Contains(t, out, "wake")
}

func TestAutomationsListJSONAndEmpty(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, map[string]any{"data": []any{}})
	}))

	e := newEnv(t, newAutomationsList(), "dev", "--json")
	require.NoError(t, runAutomationsList(e.ctx, testSession(api)))
	assert.JSONEq(t, `{"sprite":"dev","automations":[]}`, e.out.String())

	e = newEnv(t, newAutomationsList(), "dev")
	require.NoError(t, runAutomationsList(e.ctx, testSession(api)))
	assert.Equal(t, "Sprite dev has no automations\n", e.out.String())
}

func TestAutomationsListRefusesSprites1(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_1", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
	}))

	e := newEnv(t, newAutomationsList(), "dev")
	require.ErrorContains(t, runAutomationsList(e.ctx, testSession(api)), "automations is not available for sprite dev, which runs on Sprites 1")
}

func TestAutomationsGet(t *testing.T) {
	api := automationAPI(t)

	// The sprite comes from --sprite, the automation from the only argument.
	e := newEnv(t, newAutomationsGet(), "--sprite", "dev", "nightly")
	require.NoError(t, runAutomationsGet(e.ctx, testSession(api)))

	assert.Equal(t, "GET /v1/sprites/dev/automations/nightly", api.requests[1])

	out := e.out.String()
	assert.Contains(t, out, "Schedule:          0 3 * * * (Europe/Paris)\n")
	assert.Contains(t, out, "Timeout:           1m30s\n")
	assert.Contains(t, out, "After:             sleep_if_woken\n")
	assert.Contains(t, out, "Next runs:         2026-12-04T02:00:00Z, 2026-12-05T02:00:00Z\n")

	e = newEnv(t, newAutomationsGet(), "dev", "nightly", "--json")
	require.NoError(t, runAutomationsGet(e.ctx, testSession(api)))
	assert.JSONEq(t, `{"sprite":"dev","automation":`+automationReply[len(`{"data":`):len(automationReply)-1]+`}`, e.out.String())
}

func TestAutomationsGetRejectsBadNames(t *testing.T) {
	e := newEnv(t, newAutomationsGet(), "dev", "bad.name")
	require.ErrorContains(t, runAutomationsGet(e.ctx, &session{}), "invalid automation name")
}

func TestAutomationsCreateBodies(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		body string
	}{
		{
			"exec after --",
			[]string{"dev", "nightly", "--cron", "*/1 * * * *", "--exec", "--", "sh", "-c", "date >> /tmp/auto"},
			`{"when":{"type":"cron","expression":"*/1 * * * *"},"action":{"type":"exec","argv":["sh","-c","date >> /tmp/auto"]}}`,
		},
		{
			"a command implies --exec",
			[]string{"nightly", "--sprite", "dev", "--cron", "0 3 * * *", "--timeout", "2m", "--after", "sleep", "--paused", "--", "make", "backup"},
			`{"when":{"type":"cron","expression":"0 3 * * *"},"action":{"type":"exec","argv":["make","backup"],"timeout":120,"after":"sleep"},"enabled":false}`,
		},
		{
			"argv",
			[]string{"dev", "nightly", "--cron", "0 3 * * *", "--argv", `["curl","-fsS","https://example.org"]`},
			`{"when":{"type":"cron","expression":"0 3 * * *"},"action":{"type":"exec","argv":["curl","-fsS","https://example.org"]}}`,
		},
		{
			"wake with a timezone",
			[]string{"dev", "nightly", "--cron", "0 8 * * MON-FRI", "--timezone", "America/New_York", "--wake", "--timeout", "15m"},
			`{"when":{"type":"cron","expression":"0 8 * * MON-FRI","timezone":"America/New_York"},"action":{"type":"wake","timeout":900}}`,
		},
		{
			"a timeout alone is a wake",
			[]string{"dev", "nightly", "--cron", "0 8 * * *", "--timeout", "1h"},
			`{"when":{"type":"cron","expression":"0 8 * * *"},"action":{"type":"wake","timeout":3600}}`,
		},
		{
			"schedule only",
			[]string{"dev", "nightly", "--cron", "0 8 * * *"},
			`{"when":{"type":"cron","expression":"0 8 * * *"}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := automationAPI(t)

			e := newEnv(t, newAutomationsPut("create"), tc.args...)
			require.NoError(t, runAutomationsPut(e.ctx, testSession(api), "create"))

			assert.Equal(t, []string{"GET /v1/sprites/dev", "PUT /v1/sprites/dev/automations/nightly"}, api.requests)
			assert.JSONEq(t, tc.body, api.bodies[1])
			assert.Contains(t, e.out.String(), "Created automation nightly on sprite dev\n")
		})
	}
}

func TestAutomationsUpdateBodies(t *testing.T) {
	for _, tc := range []struct {
		args []string
		body string
	}{
		{[]string{"dev", "nightly", "--cron", "30 3 * * *"}, `{"when":{"type":"cron","expression":"30 3 * * *"}}`},
		{[]string{"dev", "nightly", "--wake", "--timeout", "10s"}, `{"action":{"type":"wake","timeout":10}}`},
		{[]string{"dev", "nightly", "--paused"}, `{"enabled":false}`},
	} {
		api := automationAPI(t)

		e := newEnv(t, newAutomationsPut("update"), tc.args...)
		require.NoError(t, runAutomationsPut(e.ctx, testSession(api), "update"), tc.args)

		assert.Equal(t, "PUT /v1/sprites/dev/automations/nightly", api.requests[1])
		assert.JSONEq(t, tc.body, api.bodies[1], tc.args)
		assert.Contains(t, e.out.String(), "Updated automation nightly")
	}
}

func TestAutomationsPutFromFile(t *testing.T) {
	api := automationAPI(t)

	dir := t.TempDir()
	writeFile(t, dir, "a.json", `{"when":{"type":"cron","expression":"0 1 * * *"},"enabled":false}`)

	e := newEnv(t, newAutomationsPut("create"), "dev", "nightly", "-f", filepath.Join(dir, "a.json"), "--json")
	require.NoError(t, runAutomationsPut(e.ctx, testSession(api), "create"))
	assert.JSONEq(t, `{"when":{"type":"cron","expression":"0 1 * * *"},"enabled":false}`, api.bodies[1])

	e = newEnv(t, newAutomationsPut("update"), "dev", "nightly", "-f", "-")
	e.in.WriteString(`{"enabled":true}`)
	require.NoError(t, runAutomationsPut(e.ctx, testSession(api), "update"))
	assert.JSONEq(t, `{"enabled":true}`, api.bodies[3])
}

func TestAutomationsPutValidation(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "nowhen.json", `{"enabled":false}`)
	writeFile(t, dir, "empty.json", `{}`)

	for _, tc := range []struct {
		action string
		args   []string
		want   string
	}{
		{"create", []string{"--wake"}, "--cron is required"},
		{"create", []string{"--cron", "* * * *"}, "exactly five fields"},
		{"create", []string{"--cron", "* * * * *", "--wake", "--", "ls"}, "choose either --wake or a command"},
		{"create", []string{"--cron", "* * * * *", "--exec"}, "--exec needs a command"},
		{"create", []string{"--cron", "* * * * *", "--argv", `["a"]`, "--", "b"}, "not both"},
		{"create", []string{"--cron", "* * * * *", "--argv", `"a"`}, "--argv must be a JSON array"},
		{"create", []string{"--cron", "* * * * *", "--wake", "--after", "sleep"}, "--after only applies to an exec action"},
		{"create", []string{"--cron", "* * * * *", "--after", "nap", "--", "ls"}, "invalid --after"},
		{"create", []string{"--cron", "* * * * *", "--timeout", "1500ms"}, "whole seconds"},
		{"create", []string{"--cron", "* * * * *", "--timeout", "25h"}, "whole seconds from 1s to 24h"},
		{"create", []string{"--cron", "* * * * *", "--argv", `[""]`}, "may not be empty"},
		{"create", []string{"--timezone", "UTC", "--cron", ""}, "--cron is required"},
		{"update", []string{"--timezone", "UTC"}, "--timezone needs --cron"},
		{"update", nil, "nothing to change"},
		{"update", []string{"--timeout", "5s"}, "changing --timeout needs the action"},
		{"create", []string{"-f", filepath.Join(dir, "nowhen.json")}, `must set "when"`},
		{"update", []string{"-f", filepath.Join(dir, "empty.json")}, "has no changes"},
		{"update", []string{"-f", filepath.Join(dir, "empty.json"), "--paused"}, "--file replaces --paused"},
		{"update", []string{"-f", filepath.Join(dir, "empty.json"), "--", "ls"}, "--file replaces a command"},
	} {
		api := automationAPI(t)

		e := newEnv(t, newAutomationsPut(tc.action), append([]string{"dev", "nightly"}, tc.args...)...)
		require.ErrorContains(t, runAutomationsPut(e.ctx, testSession(api), tc.action), tc.want, tc.args)
		assert.Len(t, api.requests, 1, "nothing is sent for %v", tc.args)
	}
}

func TestAutomationsArgs(t *testing.T) {
	cmd := newAutomationsPut("create")
	require.NoError(t, cmd.ParseFlags([]string{"dev", "nightly", "--", "a", "b", "c"}))
	assert.NoError(t, cmd.Args(cmd, cmd.Flags().Args()))

	cmd = newAutomationsPut("create")
	require.NoError(t, cmd.ParseFlags([]string{"dev", "nightly", "ls"}))
	assert.ErrorContains(t, cmd.Args(cmd, cmd.Flags().Args()), "put the command to run after --")

	cmd = newAutomationsGet()
	require.NoError(t, cmd.ParseFlags([]string{"nightly", "--", "ls"}))
	assert.ErrorContains(t, cmd.Args(cmd, cmd.Flags().Args()), "takes no command")
}

func TestAutomationsPauseResume(t *testing.T) {
	for action, enabled := range map[string]string{"pause": "false", "resume": "true"} {
		api := automationAPI(t)

		e := newEnv(t, newAutomationsToggle(action), "dev", "nightly")
		require.NoError(t, runAutomationsToggle(e.ctx, testSession(api), action))

		assert.Equal(t, "PUT /v1/sprites/dev/automations/nightly", api.requests[1])
		assert.JSONEq(t, `{"enabled":`+enabled+`}`, api.bodies[1])
	}
}

func TestAutomationsRun(t *testing.T) {
	api := automationAPI(t)

	e := newEnv(t, newAutomationsRun(), "dev", "nightly")
	require.NoError(t, runAutomationsRun(e.ctx, testSession(api)))

	assert.Equal(t, "POST /v1/sprites/dev/automations/nightly/run", api.requests[1])
	assert.Contains(t, e.out.String(), "Started automation nightly on sprite dev\n")
	assert.Contains(t, e.out.String(), "fly sprites automations get dev nightly")

	e = newEnv(t, newAutomationsRun(), "dev", "nightly", "--json")
	require.NoError(t, runAutomationsRun(e.ctx, testSession(api)))
	assert.Contains(t, e.out.String(), `"sprite": "dev"`)
	assert.Contains(t, e.out.String(), `"last_exit_code": 3`)
}

func TestAutomationsDelete(t *testing.T) {
	api := automationAPI(t)

	e := newEnv(t, newAutomationsDelete(), "dev", "nightly", "--yes", "--json")
	require.NoError(t, runAutomationsDelete(e.ctx, testSession(api)))

	assert.Equal(t, "DELETE /v1/sprites/dev/automations/nightly", api.requests[1])
	assert.JSONEq(t, `{"sprite":"dev","name":"nightly","deleted":true}`, e.out.String())
}

func TestAutomationsDeleteNeedsConfirmation(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
	}))

	e := newEnv(t, newAutomationsDelete(), "dev", "nightly")
	require.ErrorContains(t, runAutomationsDelete(e.ctx, testSession(api)), "deleting an automation needs confirmation")

	answer(t, false)
	e = newEnv(t, newAutomationsDelete(), "dev", "nightly")
	require.NoError(t, runAutomationsDelete(e.ctx, testSession(api)))
	assert.Contains(t, e.out.String(), "Cancelled.")
}

func TestAutomationsReportsAPIErrors(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		writeJSONResponse(w, map[string]any{"error": map[string]any{"code": "invalid_automation", "message": "timezone must be an IANA time zone name"}})
	}))

	e := newEnv(t, newAutomationsPut("create"), "dev", "nightly", "--cron", "* * * * *", "--timezone", "Mars/Base")
	require.ErrorContains(t, runAutomationsPut(e.ctx, testSession(api), "create"),
		"failed to create automation nightly: timezone must be an IANA time zone name")
}
