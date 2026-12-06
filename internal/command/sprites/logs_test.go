package sprites

import (
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLogsNoTail(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/sprites/dev/services" {
			writeJSONResponse(w, map[string]any{"data": map[string]any{"web": map[string]any{}}})
			return
		}

		ndjsonReply(w,
			`{"type":"log","at_ms":1767225600000,"data":"booted\n","stream":"stdout"}`,
			`{"type":"log","at_ms":1767225601000,"data":"listening","service":"web","stream":"stdout"}`,
			`{"type":"logs_status","status":"complete"}`,
		)
	}))

	e := newEnv(t, newLogs(), "dev", "--no-tail", "--service", "web")
	require.NoError(t, runLogs(e.ctx, testSession(api)))

	assert.Equal(t, []string{"GET /v1/sprites/dev", "GET /v1/sprites/dev/services", "GET /v1/sprites/dev/logs?service=web"}, api.requests)
	assert.Equal(t, "2026-01-01T00:00:00Z booted\n2026-01-01T00:00:01Z [web] listening\n", e.out.String())
}

func TestLogsUnknownService(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/sprites/dev/services" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		writeJSONResponse(w, map[string]any{"data": map[string]any{"web": map[string]any{}}})
	}))

	e := newEnv(t, newLogs(), "dev", "--no-tail", "--service", "nosuch")
	require.EqualError(t, runLogs(e.ctx, testSession(api)), "sprite dev has no service named nosuch")
}

func TestLogsJSONPrintsEachLine(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		ndjsonReply(w,
			`{"type":"log","at_ms":1,"data":"a"}`,
			`{"type":"logs_status","status":"complete"}`,
		)
	}))

	e := newEnv(t, newLogs(), "dev", "--no-tail", "--json")
	require.NoError(t, runLogs(e.ctx, testSession(api)))
	assert.Equal(t, `{"type":"log","at_ms":1,"data":"a"}`+"\n", e.out.String())
}

func TestLogsFollowReconnectsWithoutRepeating(t *testing.T) {
	var (
		mu    sync.Mutex
		calls int
	)

	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()

		assert.Equal(t, "true", r.URL.Query().Get("follow"))
		assert.Equal(t, "3600000", r.URL.Query().Get("timeout_ms"))

		if n == 1 {
			ndjsonReply(w,
				`{"type":"log","at_ms":1000,"data":"one"}`,
				`{"type":"logs_status","status":"following"}`,
				`{"type":"log","at_ms":2000,"data":"two"}`,
				`{"type":"logs_status","status":"timeout"}`,
			)

			return
		}

		// A new follow starts with recent lines again.
		ndjsonReply(w,
			`{"type":"log","at_ms":1000,"data":"one"}`,
			`{"type":"log","at_ms":2000,"data":"two"}`,
			`{"type":"log","at_ms":3000,"data":"three"}`,
			`{"type":"logs_status","status":"complete"}`,
		)
	}))

	e := newEnv(t, newLogs(), "dev")
	require.NoError(t, runLogs(e.ctx, testSession(api)))

	mu.Lock()
	assert.Equal(t, 2, calls)
	mu.Unlock()
	assert.Equal(t,
		"1970-01-01T00:00:01Z one\n1970-01-01T00:00:02Z two\n1970-01-01T00:00:03Z three\n",
		e.out.String())
}

func TestLogsFollowReconnectKeepsLinesSharingTheLastMillisecond(t *testing.T) {
	var (
		mu    sync.Mutex
		calls int
	)

	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()

		if n == 1 {
			ndjsonReply(w,
				`{"type":"log","at_ms":2000,"data":"a"}`,
				`{"type":"log","at_ms":2000,"data":"same"}`,
				`{"type":"logs_status","status":"timeout"}`,
			)

			return
		}

		// "b" and the second "same" were written in the same millisecond
		// as the last lines printed, but after the first stream ended.
		ndjsonReply(w,
			`{"type":"log","at_ms":1000,"data":"old"}`,
			`{"type":"log","at_ms":2000,"data":"a"}`,
			`{"type":"log","at_ms":2000,"data":"same"}`,
			`{"type":"log","at_ms":2000,"data":"b"}`,
			`{"type":"log","at_ms":2000,"data":"same"}`,
			`{"type":"log","at_ms":3000,"data":"c"}`,
			`{"type":"logs_status","status":"complete"}`,
		)
	}))

	e := newEnv(t, newLogs(), "dev")
	require.NoError(t, runLogs(e.ctx, testSession(api)))

	assert.Equal(t,
		"1970-01-01T00:00:02Z a\n1970-01-01T00:00:02Z same\n"+
			"1970-01-01T00:00:02Z b\n1970-01-01T00:00:02Z same\n1970-01-01T00:00:03Z c\n",
		e.out.String())
}

func TestLogsStreamErrors(t *testing.T) {
	for _, tc := range []struct {
		lines []string
		want  string
	}{
		{[]string{`{"type":"error","error":{"code":"rate_limited","message":"too many log streams"}}`}, "failed to read logs: too many log streams (rate_limited)"},
		{[]string{`{"type":"log","at_ms":1,"data":"a"}`}, "the Sprites API ended the log stream early"},
	} {
		api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
			ndjsonReply(w, tc.lines...)
		}))

		e := newEnv(t, newLogs(), "dev", "--no-tail")
		require.EqualError(t, runLogs(e.ctx, testSession(api)), tc.want)
	}
}

func TestLogsRefusesSprites1(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_1", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
	}))

	e := newEnv(t, newLogs(), "dev")
	require.EqualError(t, runLogs(e.ctx, testSession(api)), "logs is not available for sprite dev, which runs on Sprites 1")
}
