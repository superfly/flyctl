package sprites

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStopAndSuspendSendShutdownTimeout(t *testing.T) {
	for _, tc := range []struct {
		suspend bool
		args    []string
		path    string
		body    string
	}{
		{false, []string{"--shutdown-timeout", "2m"}, "stop", `{"shutdown_timeout_ms":120000}`},
		{false, []string{"--cold", "--shutdown-timeout", "1500ms", "--wake-after", "1h"}, "stop", `{"cold":true,"shutdown_timeout_ms":1500,"wake_after_ms":3600000}`},
		{false, []string{"--force", "--yes", "--cold"}, "stop", `{"cold":true,"force":true}`},
		{true, []string{"--shutdown-timeout", "30s"}, "suspend", `{"shutdown_timeout_ms":30000}`},
		{true, nil, "suspend", `{}`},
	} {
		api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
			ndjsonReply(w, `{"type":"sprite_stopped","status":"warm_stopped"}`)
		}))

		args := append([]string{"dev"}, tc.args...)
		if tc.suspend {
			e := newEnv(t, newSuspend(), args...)
			require.NoError(t, runSuspend(e.ctx, testSession(api)), tc.args)
		} else {
			e := newEnv(t, newStop(), args...)
			require.NoError(t, runStop(e.ctx, testSession(api)), tc.args)
		}

		require.Len(t, api.requests, 2)
		assert.Equal(t, "POST /v1/sprites/dev/"+tc.path, api.requests[1])
		assert.JSONEq(t, tc.body, api.bodies[1], tc.args)
	}
}

func TestShutdownTimeoutRefusesBadValues(t *testing.T) {
	for _, tc := range []struct {
		suspend bool
		args    []string
		want    string
	}{
		{false, []string{"--shutdown-timeout", "0s"}, "invalid --shutdown-timeout 0s: must be positive"},
		{false, []string{"--shutdown-timeout", "6m"}, "invalid --shutdown-timeout 6m0s: must be at most 5m0s"},
		{false, []string{"--shutdown-timeout", "10s", "--force", "--yes"}, "--shutdown-timeout and --force cannot be combined"},
		{true, []string{"--shutdown-timeout", "-1s"}, "must be positive"},
	} {
		api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {}))

		args := append([]string{"dev"}, tc.args...)

		var err error
		if tc.suspend {
			e := newEnv(t, newSuspend(), args...)
			err = runSuspend(e.ctx, testSession(api))
		} else {
			e := newEnv(t, newStop(), args...)
			err = runStop(e.ctx, testSession(api))
		}

		require.Error(t, err, tc.args)
		assert.Contains(t, err.Error(), tc.want)
		assert.Empty(t, api.requests, "nothing is sent for %v", tc.args)
	}
}
