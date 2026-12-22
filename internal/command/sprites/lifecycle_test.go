package sprites

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStartStreamsProgress(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		ndjsonReply(w,
			`{"type":"sprite_status","accepted":"start","status":"stopped"}`,
			`{"type":"sprite_status","status":"booting"}`,
			`{"type":"vm","from":"stopped","status":"running"}`,
		)
	}))

	e := newEnv(t, newStart(), "dev", "--cold")
	require.NoError(t, runStart(e.ctx, testSession(api)))

	assert.Equal(t, []string{"GET /v1/sprites/dev", "POST /v1/sprites/dev/start"}, api.requests)
	assert.JSONEq(t, `{"cold":true}`, api.bodies[1])
	assert.Contains(t, e.out.String(), "  booting\n")
	assert.Contains(t, e.out.String(), "Sprite dev is running (from stopped)")
}

func TestStartJSON(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		ndjsonReply(w,
			`{"type":"sprite_status","status":"resuming"}`,
			`{"type":"sprite_resumed","from":"suspended","status":"running"}`,
		)
	}))

	e := newEnv(t, newStart(), "dev", "--json")
	require.NoError(t, runStart(e.ctx, testSession(api)))

	assert.JSONEq(t, `{"sprite":"dev","status":"running","from":"suspended"}`, e.out.String())
	assert.Contains(t, e.errOut.String(), "resuming", "progress goes to stderr with --json")
	assert.JSONEq(t, `{}`, api.bodies[1])
}

func TestStopSendsOptions(t *testing.T) {
	for _, tc := range []struct {
		args []string
		body string
	}{
		{nil, `{}`},
		{[]string{"--cold"}, `{"cold":true}`},
		{[]string{"--suspend", "--wake-after", "90s"}, `{"mode":"suspend","wake_after_ms":90000}`},
		{[]string{"--force", "--yes"}, `{"force":true}`},
	} {
		api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
			ndjsonReply(w, `{"type":"sprite_stopped","status":"warm_stopped","mode":"warm"}`)
		}))

		e := newEnv(t, newStop(), append([]string{"dev"}, tc.args...)...)
		require.NoError(t, runStop(e.ctx, testSession(api)), tc.args)

		require.Len(t, api.requests, 2)
		assert.Equal(t, "POST /v1/sprites/dev/stop", api.requests[1])
		assert.JSONEq(t, tc.body, api.bodies[1], tc.args)
		assert.Contains(t, e.out.String(), "Sprite dev is warm stopped")
	}
}

func TestStopWakeAfterIsReported(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		ndjsonReply(w, `{"type":"sprite_stopped","status":"warm_stopped"}`)
	}))

	e := newEnv(t, newStop(), "dev", "--wake-after", "8h", "--json")
	require.NoError(t, runStop(e.ctx, testSession(api)))
	assert.JSONEq(t, `{"sprite":"dev","status":"warm_stopped","wake_after_ms":28800000}`, e.out.String())
}

func TestStopValidation(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--cold", "--suspend"}, "cannot be combined"},
		{[]string{"--suspend", "--force", "--yes"}, "use --cold --force"},
		{[]string{"--wake-after=-1m"}, "must be positive"},
	} {
		e := newEnv(t, newStop(), append([]string{"dev"}, tc.args...)...)
		require.ErrorContains(t, runStop(e.ctx, &session{}), tc.want)
	}
}

func TestStopForceNeedsConfirmation(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
	}))

	e := newEnv(t, newStop(), "dev", "--force")
	require.ErrorContains(t, runStop(e.ctx, testSession(api)), "force-stopping a sprite needs confirmation")

	answer(t, false)
	e = newEnv(t, newStop(), "dev", "--force")
	require.NoError(t, runStop(e.ctx, testSession(api)))
	assert.Contains(t, e.out.String(), "Cancelled.")
}

func TestSuspendReportsWhyItCouldNot(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		ndjsonReply(w,
			`{"type":"sprite_status","accepted":"suspend","status":"suspending"}`,
			`{"type":"sprite_stopped","status":"warm_stopped","mode":"suspend","reason":"network_policy"}`,
		)
	}))

	e := newEnv(t, newSuspend(), "dev")
	require.NoError(t, runSuspend(e.ctx, testSession(api)))

	assert.Equal(t, "POST /v1/sprites/dev/suspend", api.requests[1])
	assert.Contains(t, e.out.String(), "Sprite dev is warm stopped: it could not be suspended (network_policy)")
}

func TestLifecycleStreamErrors(t *testing.T) {
	for _, tc := range []struct {
		lines []string
		want  string
	}{
		{[]string{`{"type":"error","error":{"code":"already_running","message":"the sprite is already running"}}`}, "failed to start sprite dev: the sprite is already running (already_running)"},
		{[]string{`{"type":"sprite_status","status":"booting"}`}, "failed to start sprite dev: the Sprites API ended the stream without a result"},
	} {
		api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
			ndjsonReply(w, tc.lines...)
		}))

		e := newEnv(t, newStart(), "dev")
		require.EqualError(t, runStart(e.ctx, testSession(api)), tc.want)
	}
}

func TestLifecycleRefusesSprites1(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_1", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
	}))

	for _, tc := range []struct {
		cmd  *cobra.Command
		run  func(context.Context, *session) error
		args []string
	}{
		{newStart(), runStart, []string{"dev"}},
		{newStop(), runStop, []string{"dev", "--force"}},
		{newSuspend(), runSuspend, []string{"dev"}},
		{newKeepAwake(), runKeepAwake, []string{"dev", "--for", "5m"}},
		{newKeepAwake(), runKeepAwake, []string{"dev"}},
	} {
		e := newEnv(t, tc.cmd, tc.args...)
		require.ErrorContains(t, tc.run(e.ctx, testSession(api)), "which runs on Sprites 1", tc.cmd.Name())
	}
}

func TestKeepAwake(t *testing.T) {
	until := time.Now().Add(30 * time.Minute).UnixMilli()

	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		lease := map[string]any{"auto_idle": true, "idle_timeout_ms": 30000, "keep_awake_until_ms": until, "max_keep_awake_ms": 3600000}
		if r.Method == http.MethodDelete {
			lease["keep_awake_until_ms"] = nil
		}

		writeJSONResponse(w, lease)
	}))

	e := newEnv(t, newKeepAwake(), "dev", "--for", "30m")
	require.NoError(t, runKeepAwake(e.ctx, testSession(api)))
	assert.Equal(t, "POST /v1/sprites/dev/keep-awake", api.requests[1])
	assert.JSONEq(t, `{"duration_ms":1800000}`, api.bodies[1])
	assert.Contains(t, e.out.String(), "Sprite dev stays awake until")
	assert.Contains(t, e.out.String(), "it goes idle after 30s without activity")

	e = newEnv(t, newKeepAwake(), "dev", "--release", "--json")
	require.NoError(t, runKeepAwake(e.ctx, testSession(api)))
	assert.Equal(t, "DELETE /v1/sprites/dev/keep-awake", api.requests[3])
	assert.JSONEq(t, `{"sprite":"dev","auto_idle":true,"idle_timeout_ms":30000,"keep_awake_until_ms":null,"max_keep_awake_ms":3600000}`, e.out.String())
}

// Without --for or --release, keep-awake shows the hold and changes nothing.
func TestKeepAwakeShowsTheHold(t *testing.T) {
	until := time.Now().Add(20 * time.Minute).UnixMilli()

	var lease map[string]any

	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, lease)
	}))

	lease = map[string]any{"auto_idle": true, "idle_timeout_ms": 30000, "keep_awake_until_ms": until, "max_keep_awake_ms": 3600000}

	e := newEnv(t, newKeepAwake(), "dev")
	require.NoError(t, runKeepAwake(e.ctx, testSession(api)))
	assert.Equal(t, []string{"GET /v1/sprites/dev", "GET /v1/sprites/dev/keep-awake"}, api.requests)
	assert.True(t, strings.HasPrefix(e.out.String(), "Sprite dev stays awake until "), e.out.String())
	assert.Contains(t, e.out.String(), "after that it goes idle after 30s without activity")

	lease = map[string]any{"auto_idle": false, "idle_timeout_ms": 30000, "keep_awake_until_ms": nil, "max_keep_awake_ms": 3600000}

	e = newEnv(t, newKeepAwake(), "dev")
	require.NoError(t, runKeepAwake(e.ctx, testSession(api)))
	assert.Equal(t, "Sprite dev has no keep-awake hold: it stays running until you stop it\n", e.out.String())

	e = newEnv(t, newKeepAwake(), "dev", "--json")
	require.NoError(t, runKeepAwake(e.ctx, testSession(api)))
	assert.JSONEq(t, `{"sprite":"dev","auto_idle":false,"idle_timeout_ms":30000,"keep_awake_until_ms":null,"max_keep_awake_ms":3600000}`, e.out.String())
}

func TestKeepAwakeValidation(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--for", "0s"}, "invalid --for 0s: must be from 1s to 1h"},
		{[]string{"--for", "5m", "--release"}, "cannot be combined"},
		{[]string{"--for=-5m"}, "invalid --for -5m0s: must be from 1s to 1h"},
		{[]string{"--for", "500ms"}, "invalid --for 500ms: must be from 1s to 1h"},
		{[]string{"--for", "2h"}, "invalid --for 2h0m0s: must be from 1s to 1h"},
	} {
		e := newEnv(t, newKeepAwake(), append([]string{"dev"}, tc.args...)...)
		require.ErrorContains(t, runKeepAwake(e.ctx, &session{}), tc.want)
	}
}
