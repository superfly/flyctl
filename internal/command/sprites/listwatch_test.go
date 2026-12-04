package sprites

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/flyerr"
)

func TestListWatchNeedsPersonAtTerminal(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s", r.URL)
	})

	for _, tc := range []struct {
		name      string
		stdinTTY  bool
		stdoutTTY bool
		agent     string
		hint      string
	}{
		{name: "piped", stdinTTY: true, hint: "Run fly sprites list without --watch"},
		{name: "no terminal", hint: "Run fly sprites list without --watch"},
		{name: "coding agent", stdinTTY: true, stdoutTTY: true, agent: "CLAUDECODE", hint: "CLAUDECODE is set"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, newList(), "--watch")
			e.ios.SetStdinTTY(tc.stdinTTY)
			e.ios.SetStdoutTTY(tc.stdoutTTY)
			e.ios.SetAgentRun(tc.agent)

			err := runList(e.ctx, testSession(api))
			require.EqualError(t, err, "--watch is not supported for non-interactive sessions")
			assert.Contains(t, flyerr.GetErrorSuggestion(err), tc.hint)
		})
	}
}

// TestListWatchFollowsChangefeed opens the feed, lists once it is following,
// applies changes, and reopens the feed when it times out.
func TestListWatchFollowsChangefeed(t *testing.T) {
	var (
		mu     sync.Mutex
		feeds  int
		cancel context.CancelFunc
	)

	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/changefeed":
			mu.Lock()
			feeds++
			n := feeds
			mu.Unlock()

			w.Header().Set("Content-Type", "application/x-ndjson")

			if n > 1 {
				// The reopened feed: stop the watch, as Ctrl+C would.
				_, _ = w.Write([]byte(`{"type":"changefeed_status","status":"following"}` + "\n"))
				w.(http.Flusher).Flush()
				time.Sleep(300 * time.Millisecond)
				cancel()

				return
			}

			_, _ = w.Write([]byte(strings.Join([]string{
				`{"type":"changefeed_status","scope":"org","status":"following","heartbeat_ms":15000}`,
				`{"type":"sprite","sprite":{"name":"beta","cluster_id":"default","status":"warm_stopped","labels":[],"updated_at_ms":1796323647168}}`,
				`{"type":"sprite","sprite":{"name":"gamma","cluster_id":"default","status":"booting","url":"https://gamma.example"}}`,
				`{"type":"sprite","sprite":{"name":"other","cluster_id":"c2","status":"running"}}`,
				`{"type":"sprite_deleted","ref":"default/alpha","name":"alpha","cluster_id":"default"}`,
				`{"type":"heartbeat","at_ms":1}`,
			}, "\n") + "\n"))
			w.(http.Flusher).Flush()

			// Long enough for a redraw, then end the feed as an hour would.
			time.Sleep(4 * redrawDelay)
			_, _ = w.Write([]byte(`{"type":"changefeed_status","status":"timeout"}` + "\n"))
		case "/v1/sprites":
			writeJSONResponse(w, map[string]any{
				"sprites": []any{
					map[string]any{"name": "alpha", "status": "running", "url": "https://alpha.example"},
					map[string]any{"name": "beta", "status": "running", "url": "https://beta.example", "url_settings": map[string]any{"auth": "public"}},
				},
				"org": map[string]any{"name": "acme", "running": 2, "running_limit": 10, "warm_limit": 5},
			})
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	})

	e := newEnv(t, newList(), "--watch")
	e.ios.SetStdinTTY(true)
	e.ios.SetStdoutTTY(true)

	var ctx context.Context
	ctx, cancel = context.WithCancel(e.ctx)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- runList(ctx, testSession(api)) }()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("watch did not stop when cancelled")
	}

	assert.Equal(t, []string{
		"GET /v1/changefeed?timeout_ms=3600000",
		"GET /v1/sprites?max_results=100",
		"GET /v1/changefeed?timeout_ms=3600000",
		"GET /v1/sprites?max_results=100",
	}, api.requests, "the feed opens before each listing")

	// The draw after the first feed's changes, before the reopened one.
	draws := strings.Split(e.out.String(), "\033[H\033[2J")
	var changed string
	for _, d := range draws {
		if strings.Contains(d, "gamma") {
			changed = d

			break
		}
	}
	require.NotEmpty(t, changed, e.out.String())

	assert.NotContains(t, changed, "alpha", "deleted sprites leave the list")
	assert.NotContains(t, changed, "other", "sprites in other clusters are not listed")
	assert.Regexp(t, `beta\s+│\s+warm\s+│\s+beta\.example \(public\)`, changed, "the feed's status replaces the list's; what it leaves out is kept")
	assert.Regexp(t, `gamma\s+│\s+running\s+│\s+gamma\.example`, changed)
	assert.Contains(t, changed, "acme: 1 / 10 running, 1 / 5 warm (2 total)")
	assert.Contains(t, changed, "Following changes")
}

func TestListWatchPollsWithoutChangefeed(t *testing.T) {
	var (
		mu     sync.Mutex
		lists  int
		cancel context.CancelFunc
	)

	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/changefeed":
			w.WriteHeader(http.StatusForbidden)
			writeJSONResponse(w, map[string]any{"error": "forbidden", "message": "a full-access token is required"})
		case "/v1/sprites":
			mu.Lock()
			lists++
			if lists == 2 {
				cancel()
			}
			mu.Unlock()

			writeJSONResponse(w, map[string]any{"sprites": []any{map[string]any{"name": "alpha", "status": "running"}}})
		}
	})

	e := newEnv(t, newList(), "--watch")
	e.ios.SetStdinTTY(true)
	e.ios.SetStdoutTTY(true)

	var ctx context.Context
	ctx, cancel = context.WithCancel(e.ctx)
	defer cancel()

	require.NoError(t, runList(ctx, testSession(api)))

	assert.Equal(t, "GET /v1/changefeed?timeout_ms=3600000", api.requests[0])
	assert.Contains(t, e.out.String(), "alpha")
	assert.Contains(t, e.out.String(), "the change feed is not available: a full-access token is required")
}

// A feed that fails to open with a 503, or breaks right after opening, is
// opened again after a growing delay rather than at once, and is not given
// up for polling.
func TestListWatchRetriesBrokenChangefeed(t *testing.T) {
	initial, maxDelay := feedRetryInitial, feedRetryMax
	feedRetryInitial, feedRetryMax = 50*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { feedRetryInitial, feedRetryMax = initial, maxDelay })

	var (
		mu     sync.Mutex
		opens  []time.Time
		cancel context.CancelFunc
	)

	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/changefeed":
			mu.Lock()
			opens = append(opens, time.Now())
			n := len(opens)
			mu.Unlock()

			switch {
			case n == 1:
				w.WriteHeader(http.StatusServiceUnavailable)
			case n < 4:
				// Following, then cut off without a word.
				w.Header().Set("Content-Type", "application/x-ndjson")
				_, _ = w.Write([]byte(`{"type":"changefeed_status","status":"following"}` + "\n"))
			default:
				cancel()
			}
		case "/v1/sprites":
			writeJSONResponse(w, map[string]any{"sprites": []any{map[string]any{"name": "alpha", "status": "running"}}})
		}
	})

	e := newEnv(t, newList(), "--watch")
	e.ios.SetStdinTTY(true)
	e.ios.SetStdoutTTY(true)

	var ctx context.Context
	ctx, cancel = context.WithCancel(e.ctx)
	defer cancel()

	require.NoError(t, runList(ctx, testSession(api)))

	mu.Lock()
	defer mu.Unlock()

	require.Len(t, opens, 4)
	for i, want := range []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond} {
		assert.GreaterOrEqual(t, opens[i+1].Sub(opens[i]), want, "reopen %d waits", i+1)
	}

	assert.NotContains(t, e.out.String(), "the change feed is not available", "a 503 is not a reason to poll")
	assert.Contains(t, e.errOut.String(), "The change feed was lost")
}

func TestListStatus(t *testing.T) {
	for in, want := range map[string]string{
		"running": "running", "resuming": "running", "warm_stopped": "warm", "suspending": "warm",
		"stopped": "cold", "failed": "error", "cold": "cold",
	} {
		assert.Equal(t, want, listStatus(in), in)
	}
}
