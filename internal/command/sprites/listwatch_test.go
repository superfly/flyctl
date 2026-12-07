package sprites

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sprites "github.com/superfly/sprites-go"

	"github.com/superfly/flyctl/internal/flyerr"
)

// A coding agent would wait on --watch until its tool timed out, so it is
// refused.
func TestListWatchRefusesCodingAgent(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s", r.URL)
	})

	for _, tc := range []struct {
		name     string
		terminal bool
		hint     string
	}{
		{name: "terminal", terminal: true, hint: "CLAUDECODE is set"},
		{name: "piped", hint: "Run fly sprites list without --watch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, newList(), "--watch")
			e.ios.SetStdinTTY(tc.terminal)
			e.ios.SetStdoutTTY(tc.terminal)
			e.ios.SetAgentRun("CLAUDECODE")

			err := runList(e.ctx, testSession(api))
			require.EqualError(t, err, "--watch is not supported for non-interactive sessions")
			assert.Contains(t, flyerr.GetErrorSuggestion(err), tc.hint)
		})
	}
}

// Piped, as to tee, --watch prints each listing after the last, without
// clearing the screen, as it did before the change feed.
func TestListWatchPiped(t *testing.T) {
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
			if lists == 3 {
				cancel()
			}
			mu.Unlock()

			writeJSONResponse(w, map[string]any{"sprites": []any{map[string]any{"name": "alpha", "status": "running"}}})
		}
	})

	e := newEnv(t, newList(), "--watch")

	var ctx context.Context
	ctx, cancel = context.WithCancel(e.ctx)
	defer cancel()

	require.NoError(t, runList(ctx, testSession(api)))

	out := e.out.String()
	assert.NotContains(t, out, "\033[")
	assert.Equal(t, 2, strings.Count(out, "alpha"), out)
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

func fastFeedRetries(t *testing.T) {
	t.Helper()

	initial, maxDelay, giveUp, firstGiveUp, interval := feedRetryInitial, feedRetryMax, feedGiveUp, feedFirstGiveUp, watchInterval
	feedRetryInitial, feedRetryMax, feedGiveUp, feedFirstGiveUp, watchInterval = 5*time.Millisecond, 20*time.Millisecond, time.Minute, time.Minute, 20*time.Millisecond
	t.Cleanup(func() {
		feedRetryInitial, feedRetryMax, feedGiveUp, feedFirstGiveUp, watchInterval = initial, maxDelay, giveUp, firstGiveUp, interval
	})
}

// watchUntil runs list --watch against handler, which is given a cancel
// function to stop the watch with, as Ctrl+C would.
func watchUntil(t *testing.T, handler func(cancel context.CancelFunc, w http.ResponseWriter, r *http.Request)) *testEnv {
	t.Helper()

	var cancel context.CancelFunc

	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) { handler(cancel, w, r) })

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
		t.Fatal("watch did not stop")
	}

	return e
}

func writeSprites(w http.ResponseWriter) {
	writeJSONResponse(w, map[string]any{"sprites": []any{map[string]any{"name": "alpha", "status": "running"}}})
}

// A connection cut before the feed says it is following is a blip, not a
// reason to poll for the rest of the run.
func TestListWatchFeedCutBeforeFollowingIsRetried(t *testing.T) {
	fastFeedRetries(t)

	var feeds atomic.Int32

	e := watchUntil(t, func(cancel context.CancelFunc, w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/changefeed":
			if feeds.Add(1) == 1 {
				// Promise a body, then cut the connection.
				conn, buf, err := w.(http.Hijacker).Hijack()
				require.NoError(t, err)
				_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/x-ndjson\r\nContent-Length: 1000\r\n\r\n{\"type\":")
				_ = buf.Flush()
				_ = conn.Close()

				return
			}

			cancel()
		case "/v1/sprites":
			writeSprites(w)
		}
	})

	assert.NotContains(t, e.out.String(), "the change feed is not available")
	assert.Contains(t, e.errOut.String(), "The change feed was lost")
	assert.EqualValues(t, 2, feeds.Load())
}

// An error event on a live feed reopens it rather than ending the watch.
func TestListWatchErrorEventReopensFeed(t *testing.T) {
	fastFeedRetries(t)

	var feeds atomic.Int32

	e := watchUntil(t, func(cancel context.CancelFunc, w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/changefeed":
			if feeds.Add(1) > 1 {
				cancel()
				return
			}

			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = w.Write([]byte(`{"type":"changefeed_status","status":"following"}` + "\n" +
				`{"type":"error","error":"backend_restarting","message":"the API is restarting"}` + "\n"))
		case "/v1/sprites":
			writeSprites(w)
		}
	})

	assert.EqualValues(t, 2, feeds.Load())
	assert.Contains(t, e.errOut.String(), "The change feed was lost")
}

// A feed that never gets to following is given up on for polling, soon,
// since there is no list on screen yet, rather than retried forever.
func TestListWatchGivesUpOnFailingFeed(t *testing.T) {
	fastFeedRetries(t)
	feedFirstGiveUp = 50 * time.Millisecond

	var lists atomic.Int32

	e := watchUntil(t, func(cancel context.CancelFunc, w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/changefeed":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/v1/sprites":
			if lists.Add(1) == 2 {
				cancel()
			}

			writeSprites(w)
		}
	})

	assert.Contains(t, e.out.String(), "alpha")
	assert.Contains(t, e.out.String(), "the change feed is not available")
}

// A feed that opens but whose listing keeps failing counts as failing, and
// is given up on for polling too.
func TestListWatchGivesUpWhenListingKeepsFailing(t *testing.T) {
	fastFeedRetries(t)
	feedFirstGiveUp = 50 * time.Millisecond

	var feeds, ok atomic.Int32

	start := time.Now()

	e := watchUntil(t, func(cancel context.CancelFunc, w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/changefeed":
			feeds.Add(1)
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = w.Write([]byte(`{"type":"changefeed_status","status":"following"}` + "\n"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case "/v1/sprites":
			// Fails until watch has had time to give up on the feed.
			if time.Since(start) < 150*time.Millisecond {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}

			// Stop after the first polled list is drawn.
			if ok.Add(1) == 2 {
				cancel()
			}

			writeSprites(w)
		}
	})

	assert.Greater(t, feeds.Load(), int32(1))
	assert.Contains(t, e.out.String(), "the change feed is not available")
}

// While polling, one failed listing keeps the last list and tries again.
func TestListWatchPollingSurvivesTransientListFailure(t *testing.T) {
	fastFeedRetries(t)

	var lists atomic.Int32

	e := watchUntil(t, func(cancel context.CancelFunc, w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/changefeed":
			w.WriteHeader(http.StatusForbidden)
			writeJSONResponse(w, map[string]any{"error": "forbidden", "message": "a full-access token is required"})
		case "/v1/sprites":
			switch lists.Add(1) {
			case 2:
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			case 3:
				cancel()
			}

			writeSprites(w)
		}
	})

	assert.Contains(t, e.errOut.String(), "Listing the sprites failed")
	assert.GreaterOrEqual(t, lists.Load(), int32(3))
}

func TestIsRetryable(t *testing.T) {
	retryable := []error{
		&sprites.APIError{StatusCode: 503},
		&sprites.APIError{StatusCode: 504},
		syscall.ECONNRESET,
		io.ErrUnexpectedEOF,
		&url.Error{Op: "Get", URL: "https://api.example", Err: &net.DNSError{Err: "i/o timeout", Name: "api.example", IsTimeout: true}},
		&url.Error{Op: "Get", URL: "https://api.example", Err: &net.OpError{Op: "dial", Err: timeoutErr{}}},
		&sprites.APIError{StatusCode: 429},
		&url.Error{Op: "Get", URL: "https://api.example", Err: &net.DNSError{Err: "server misbehaving", Name: "api.example"}},
		&url.Error{Op: "Get", URL: "https://api.example", Err: &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ENETUNREACH)}},
		&url.Error{Op: "Get", URL: "https://api.example", Err: &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}},
	}
	for _, err := range retryable {
		assert.True(t, isRetryable(err), "%v", err)
	}

	permanent := []error{
		nil,
		context.Canceled,
		context.DeadlineExceeded,
		&url.Error{Op: "Get", URL: "https://api.example", Err: context.DeadlineExceeded},
		&sprites.APIError{StatusCode: 500},
		&sprites.APIError{StatusCode: 501},
		&sprites.APIError{StatusCode: 404},
		&url.Error{Op: "Get", URL: "https://api.sprties.dev", Err: &net.DNSError{Err: "no such host", Name: "api.sprties.dev", IsNotFound: true}},
		&url.Error{Op: "Get", URL: "https://api.example", Err: x509.UnknownAuthorityError{}},
		errors.New("tls: failed to verify certificate"),
	}
	for _, err := range permanent {
		assert.False(t, isRetryable(err), "%v", err)
	}
}

func TestListStatus(t *testing.T) {
	for in, want := range map[string]string{
		"running": "running", "resuming": "running", "warm_stopped": "warm", "suspending": "warm",
		"stopped": "cold", "failed": "error", "cold": "cold",
	} {
		assert.Equal(t, want, listStatus(in), in)
	}
}

// timeoutErr is a dial timeout, which, like Go's, also matches
// context.DeadlineExceeded.
type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func (timeoutErr) Is(target error) bool { return target == context.DeadlineExceeded }

// A 429 waits as long as the API asks, when that is longer than usual.
func TestRetryWait(t *testing.T) {
	assert.Equal(t, 7*time.Second, retryWait(&sprites.APIError{StatusCode: 429, RetryAfterSeconds: 7}, 2*time.Second))
	assert.Equal(t, 2*time.Second, retryWait(&sprites.APIError{StatusCode: 429, RetryAfterSeconds: 1}, 2*time.Second))
	assert.Equal(t, 2*time.Second, retryWait(io.ErrUnexpectedEOF, 2*time.Second))
}
