package sprites

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sprites "github.com/superfly/sprites-go"

	"github.com/superfly/flyctl/internal/flyerr"
)

func fastReconnects(t *testing.T, window time.Duration) {
	t.Helper()

	initial, maxDelay, original := reconnectInitialDelay, reconnectMaxDelay, reconnectWindow
	reconnectInitialDelay, reconnectMaxDelay, reconnectWindow = time.Millisecond, 5*time.Millisecond, window

	t.Cleanup(func() {
		reconnectInitialDelay, reconnectMaxDelay, reconnectWindow = initial, maxDelay, original
	})
}

func (c *execConn) sessionInfo(id string) {
	c.text(map[string]any{"type": "session_info", "session_id": id, "tty": c.tty})
}

// drop ends the connection as a restarting sprite does, with code, or with
// no close message at all when code is 0.
func (c *execConn) drop(code int) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	if code != 0 {
		_ = c.conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(code, "sprite_restarting"), time.Now().Add(time.Second))
	}

	// End only the sending side, and close once the client has closed its
	// end, so the client reads everything sent before the drop. Closing
	// outright while the client's messages are still unread makes Windows
	// reset the connection, and a reset discards output the client has not
	// read yet. The deadline only bounds a client that never closes.
	if hc, ok := c.conn.NetConn().(interface{ CloseWrite() error }); ok {
		_ = hc.CloseWrite()
	}
	_ = c.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	for range c.messages { //nolint:revive
	}

	_ = c.conn.Close()
}

// outputRecord is a piece of a session's output, as a sprite retains it.
type outputRecord struct {
	stderr bool
	data   string
}

// replay sends records from the output offset c asked for, the way a sprite
// does: stdout and stderr share one count, and a record the offset falls in
// is sent from there.
func (c *execConn) replay(t *testing.T, records []outputRecord) {
	offset := 0
	if v := c.query.Get("output_offset"); v != "" {
		var err error
		offset, err = strconv.Atoi(v)
		require.NoError(t, err)
	}

	at := 0
	for _, r := range records {
		end := at + len(r.data)
		if end > offset {
			data := r.data[max(offset-at, 0):]
			if r.stderr {
				c.stderr(data)
			} else {
				c.stdout(data)
			}
		}

		at = end
	}
}

func setFailExec(api *spritesAPI, n, status int) {
	api.mu.Lock()
	defer api.mu.Unlock()

	api.failExec, api.failExecStatus = n, status
}

func (a *spritesAPI) execQueryList() []map[string]string {
	a.mu.Lock()
	defer a.mu.Unlock()

	var list []map[string]string
	for _, q := range a.execQueries {
		list = append(list, map[string]string{"id": q.Get("id"), "output_offset": q.Get("output_offset"), "tty": q.Get("tty")})
	}

	return list
}

func TestExecReattachesFromLastOffset(t *testing.T) {
	for _, code := range []int{websocket.CloseServiceRestart, websocket.CloseTryAgainLater, 0} {
		t.Run(fmt.Sprintf("close=%d", code), func(t *testing.T) {
			fastReconnects(t, 5*time.Second)

			api := newSpritesAPI(t)
			api.addSprite("dev")

			records := []outputRecord{{data: "t1\n"}, {stderr: true, data: "e1\n"}, {data: "t2\nt3\n"}, {data: "t4\n"}}

			var conns atomic.Int32
			api.exec = func(c *execConn) {
				c.sessionInfo("12")

				if conns.Add(1) == 1 {
					// Part of the way into a record.
					c.stdout("t1\n")
					c.stderr("e1\n")
					c.stdout("t2\n")
					c.drop(code)

					return
				}

				c.replay(t, records)
				c.exit(4)
			}

			e := newEnv(t, newExec(), "--sprite", "dev", "--no-stdin", "--", "sh", "-c", "tick")
			err := runExec(e.ctx, api.session())

			assert.Equal(t, 4, exitCode(t, err), "the exit status comes from the reattached session")
			assert.Equal(t, "t1\nt2\nt3\nt4\n", e.out.String(), "no output is repeated or missed")
			assert.Equal(t, "e1\n", e.errOut.String(), "a quick reattach is silent")

			queries := api.execQueryList()
			require.Len(t, queries, 2)
			assert.Equal(t, map[string]string{"id": "12", "output_offset": "9", "tty": ""}, queries[1])
		})
	}
}

func TestExecReattachesInteractiveSession(t *testing.T) {
	fastReconnects(t, 5*time.Second)

	api := newSpritesAPI(t)
	api.addSprite("dev")

	keys, typing := io.Pipe()
	defer typing.Close() //nolint:errcheck

	tty := &fakeTerminal{input: keys, rows: 30, cols: 100}
	atTerminal(t, tty)

	second := make(chan struct{})
	screen := []outputRecord{{data: "$ "}, {data: "exit\r\nbye"}}

	var conns atomic.Int32
	api.exec = func(c *execConn) {
		c.sessionInfo("12")

		if conns.Add(1) == 1 {
			c.stdout("$ ")
			c.drop(0)

			return
		}

		close(second)

		var typed []byte
		for msg := range c.messages {
			typed = append(typed, msg.stdin...)
			if strings.HasSuffix(string(typed), "exit\r") {
				break
			}
		}

		c.replay(t, screen)
		c.exit(3)
	}

	e := newEnv(t, newExec(), "--sprite", "dev", "--tty", "bash")
	e.ios.SetStdoutTTY(true)

	done := make(chan error, 1)
	go func() { done <- runExec(e.ctx, api.session()) }()

	select {
	case <-second:
	case <-time.After(10 * time.Second):
		t.Fatal("the session was not reattached")
	}

	// What is typed after the reattach reaches the session.
	_, err := typing.Write([]byte("exit\r"))
	require.NoError(t, err)

	select {
	case err := <-done:
		assert.Equal(t, 3, exitCode(t, err))
	case <-time.After(10 * time.Second):
		t.Fatal("the session did not end")
	}

	out := e.out.String()
	assert.True(t, strings.HasPrefix(out, "\033[?1004;2004s$ exit\r\nbye"), "output continues where it left off: %q", out)
	assert.NotContains(t, out, "\033[2J", "a reattach from a known offset does not redraw")
	assert.True(t, tty.restored.Load(), "the terminal is restored at the end")

	queries := api.execQueryList()
	require.Len(t, queries, 2)
	assert.Equal(t, map[string]string{"id": "12", "output_offset": "2", "tty": "true"}, queries[1])
}

func TestAttachTTYReattachRedraws(t *testing.T) {
	fastReconnects(t, 5*time.Second)

	api := newSpritesAPI(t)
	api.addSprite("dev").sessions = []map[string]any{{"id": "3", "command": "bash", "tty": true}}

	keys, typing := io.Pipe()
	defer typing.Close() //nolint:errcheck

	atTerminal(t, &fakeTerminal{input: keys, rows: 24, cols: 80})

	var conns atomic.Int32
	api.exec = func(c *execConn) {
		c.sessionInfo("3")
		c.stdout("screen")

		if conns.Add(1) == 1 {
			c.drop(websocket.CloseServiceRestart)
			return
		}

		c.exit(0)
	}

	e := newEnv(t, newSessionsAttach(), "--sprite", "dev", "3")
	e.ios.SetStdoutTTY(true)

	require.NoError(t, runSessionsAttach(e.ctx, api.session()))

	// Where an attach without an offset started is not known, so the
	// reattach is shown the recent screen again, on a clean one.
	assert.Contains(t, e.out.String(), "screen\033[2J\033[Hscreen")

	queries := api.execQueryList()
	require.Len(t, queries, 2)
	assert.Empty(t, queries[1]["output_offset"])
	assert.Equal(t, "3", queries[1]["id"])
}

func TestExecDoesNotReattachWithForwardedStdin(t *testing.T) {
	fastReconnects(t, 5*time.Second)

	api := newSpritesAPI(t)
	api.addSprite("dev")

	var conns atomic.Int32
	api.exec = func(c *execConn) {
		conns.Add(1)
		c.sessionInfo("12")
		c.stdout("partial")
		c.drop(websocket.CloseServiceRestart)
	}

	// The test streams' stdin is not a terminal, so it counts as piped.
	e := newEnv(t, newExec(), "--sprite", "dev", "cat")
	e.in.WriteString("data")

	err := runExec(e.ctx, api.session())
	require.ErrorContains(t, err, "connection to session 12 lost")
	require.ErrorContains(t, err, "stdin was being forwarded")
	assert.Contains(t, flyerr.GetErrorSuggestion(err), "fly sprites sessions attach -s dev 12")

	var exitErr *flyerr.ExitCodeError
	assert.False(t, errors.As(err, &exitErr), "a lost connection is not an exit status")
	assert.EqualValues(t, 1, conns.Load(), "no reattach is tried")
}

func TestExecReattachesWithStdinFromDevNull(t *testing.T) {
	fastReconnects(t, 5*time.Second)

	api := newSpritesAPI(t)
	api.addSprite("dev")

	var conns atomic.Int32
	api.exec = func(c *execConn) {
		c.sessionInfo("12")

		if conns.Add(1) == 1 {
			c.stdout("t1\n")
			c.drop(websocket.CloseServiceRestart)

			return
		}

		c.replay(t, []outputRecord{{data: "t1\n"}, {data: "t2\n"}})
		c.exit(0)
	}

	null, err := os.Open(os.DevNull)
	require.NoError(t, err)
	t.Cleanup(func() { null.Close() })

	// As cron, CI and nohup run it: stdin is not a terminal, but holds nothing.
	e := newEnv(t, newExec(), "--sprite", "dev", "server")
	e.ios.In = null

	require.NoError(t, runExec(e.ctx, api.session()))
	assert.Equal(t, "t1\nt2\n", e.out.String())
	assert.EqualValues(t, 2, conns.Load())
}

func TestExecGivesUpReattaching(t *testing.T) {
	for _, tc := range []struct {
		name     string
		delay    time.Duration
		attempts int
	}{
		{"retry before cutoff", 0, 3},
		{"first response consumes window", 3 * time.Second, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testExecGivesUpReattaching(t, tc.delay, tc.attempts)
			})
		})
	}
}

func testExecGivesUpReattaching(t *testing.T, delay time.Duration, attempts int) {
	// With the usual backoff, retries at 500ms and 1.5s fit, but 3.5s doesn't.
	original := reconnectWindow
	reconnectWindow = 3 * time.Second
	t.Cleanup(func() { reconnectWindow = original })

	// Keep the WebSocket exchange on synctest's clock too.
	api := &spritesAPI{t: t, sprites: map[string]*fakeSprite{}}
	api.addSprite("dev")
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) && len(api.execQueryList()) > 0 {
			time.Sleep(delay)
		}
		api.serve(w, r)
	}))
	dial := server.Client().Transport.(*http.Transport).DialContext
	client := sprites.New("test-token", sprites.WithBaseURL("http://127.0.0.1"),
		sprites.WithDisableControl(), sprites.WithNetDialContext(dial))

	api.exec = func(c *execConn) {
		c.sessionInfo("12")
		c.stdout("partial")

		// From here on the sprite can't be reached.
		setFailExec(api, 1_000_000, http.StatusServiceUnavailable)
		c.drop(websocket.CloseServiceRestart)
	}

	e := newEnv(t, newExec(), "--sprite", "dev", "--no-stdin", "server")

	start := time.Now()
	err := runExec(e.ctx, &session{Client: client})

	require.ErrorContains(t, err, "could not reconnect to session 12 within 3s")
	assert.Contains(t, flyerr.GetErrorSuggestion(err), "fly sprites sessions attach -s dev 12")
	assert.Equal(t, "partial", e.out.String())
	assert.Less(t, time.Since(start), 5*time.Second)

	if attempts > 1 {
		assert.Equal(t, 1, strings.Count(e.errOut.String(), "Connection to session 12 lost"))
	} else {
		assert.Empty(t, e.errOut.String())
	}

	queries := api.execQueryList()
	require.Len(t, queries, 1+attempts)
	assert.Empty(t, queries[0]["id"])
	for _, q := range queries[1:] {
		assert.Equal(t, "12", q["id"])
		assert.Equal(t, "7", q["output_offset"])
	}
}

func TestExecStopsReattachingWhenSessionIsGone(t *testing.T) {
	fastReconnects(t, 5*time.Second)

	api := newSpritesAPI(t)

	api.exec = func(c *execConn) {
		c.sessionInfo("12")
		setFailExec(api, 1_000_000, 404)
		c.drop(0)
	}

	sp := api.addSprite("dev")
	// The sprite still lists the session, so it may be running.
	sp.sessions = []map[string]any{{"id": "12", "command": "server", "is_active": true}}

	e := newEnv(t, newExec(), "--sprite", "dev", "--no-stdin", "server")
	err := runExec(e.ctx, api.session())

	require.ErrorContains(t, err, "could not reattach to session 12")
	assert.Contains(t, flyerr.GetErrorSuggestion(err), "may still be running")
	// The SDK itself tries the legacy attach endpoint once on a 404.
	assert.Len(t, api.execQueryList(), 3, "a session that is gone is not retried")
}

// A command that ends while the connection is down takes its session with
// it. That is no reason to say it may still be running.
func TestExecSessionEndedWhileDisconnected(t *testing.T) {
	fastReconnects(t, 5*time.Second)

	api := newSpritesAPI(t)
	api.addSprite("dev")

	var conns atomic.Int32
	api.exec = func(c *execConn) {
		if conns.Add(1) == 1 {
			c.sessionInfo("12")
			c.stdout("done\n")
			c.drop(websocket.CloseServiceRestart)

			return
		}

		// The session is gone: every reattach is refused.
		c.drop(websocket.CloseInternalServerErr)
	}

	e := newEnv(t, newExec(), "--sprite", "dev", "--no-stdin", "job")
	err := runExec(e.ctx, api.session())

	require.ErrorContains(t, err, "the session ended before it could be reattached, so its exit status is not known")
	assert.NotContains(t, flyerr.GetErrorSuggestion(err), "may still be running")
	assert.Equal(t, "done\n", e.out.String())
}

// Once a reattach has skipped output the sprite no longer kept, the output
// count no longer matches the sprite's, so a later drop reattaches without
// an offset rather than asking for the wrong one.
func TestReattachAfterSkippedGapDropsOffset(t *testing.T) {
	fastReconnects(t, 5*time.Second)

	api := newSpritesAPI(t)
	api.addSprite("dev")

	var conns atomic.Int32
	api.exec = func(c *execConn) {
		switch conns.Add(1) {
		case 1:
			c.sessionInfo("12")
			c.stdout("a\n")
			c.drop(websocket.CloseServiceRestart)
		case 2:
			c.drop(websocket.CloseInternalServerErr)
		case 3:
			c.sessionInfo("12")
			c.stdout("y\n")
			c.drop(websocket.CloseServiceRestart)
		default:
			c.sessionInfo("12")
			c.stdout("z\n")
			c.exit(0)
		}
	}

	e := newEnv(t, newExec(), "--sprite", "dev", "--no-stdin", "server")
	require.NoError(t, runExec(e.ctx, api.session()))

	assert.Equal(t, "a\ny\nz\n", e.out.String())
	assert.Contains(t, e.errOut.String(), "may be missing or repeated", "a reattach without an offset says so")

	queries := api.execQueryList()
	require.Len(t, queries, 4)
	assert.Equal(t, "2", queries[1]["output_offset"])
	assert.Empty(t, queries[2]["output_offset"])
	assert.Empty(t, queries[3]["output_offset"], "no offset after a skipped gap")
}

func TestExecReattachSkipsOutputNoLongerKept(t *testing.T) {
	fastReconnects(t, 5*time.Second)

	api := newSpritesAPI(t)
	api.addSprite("dev")

	var conns atomic.Int32
	api.exec = func(c *execConn) {
		switch conns.Add(1) {
		case 1:
			c.sessionInfo("12")
			c.stdout("a\n")
			c.drop(websocket.CloseServiceRestart)
		case 2:
			// The output from that offset has been trimmed.
			c.drop(websocket.CloseInternalServerErr)
		default:
			c.sessionInfo("12")
			c.stdout("z\n")
			c.exit(0)
		}
	}

	e := newEnv(t, newExec(), "--sprite", "dev", "--no-stdin", "server")
	require.NoError(t, runExec(e.ctx, api.session()))

	assert.Equal(t, "a\nz\n", e.out.String())
	assert.Contains(t, e.errOut.String(), "is missing")

	queries := api.execQueryList()
	require.Len(t, queries, 3)
	assert.Equal(t, "2", queries[1]["output_offset"])
	assert.Empty(t, queries[2]["output_offset"])
}

func TestReattachedSessionCanDropAgain(t *testing.T) {
	fastReconnects(t, 5*time.Second)

	api := newSpritesAPI(t)
	api.addSprite("dev")

	records := []outputRecord{{data: "1\n"}, {data: "2\n"}, {data: "3\n"}}

	var conns atomic.Int32
	api.exec = func(c *execConn) {
		n := int(conns.Add(1))
		c.sessionInfo("12")

		if n < 3 {
			// Each connection delivers one more record, then drops.
			c.replay(t, records[:n])
			c.drop(websocket.CloseServiceRestart)

			return
		}

		c.replay(t, records)
		c.exit(0)
	}

	e := newEnv(t, newExec(), "--sprite", "dev", "--no-stdin", "server")
	require.NoError(t, runExec(e.ctx, api.session()))

	assert.Equal(t, "1\n2\n3\n", e.out.String())

	queries := api.execQueryList()
	require.Len(t, queries, 3)
	assert.Equal(t, "2", queries[1]["output_offset"])
	assert.Equal(t, "4", queries[2]["output_offset"])
}

func TestIsConnectionDrop(t *testing.T) {
	for _, tc := range []struct {
		err  error
		drop bool
	}{
		{nil, false},
		{&sprites.ExitError{Code: 1}, false},
		{context.Canceled, false},
		{&websocket.CloseError{Code: websocket.CloseServiceRestart}, true},
		{&websocket.CloseError{Code: websocket.CloseTryAgainLater}, true},
		{&websocket.CloseError{Code: websocket.CloseAbnormalClosure}, true},
		{&websocket.CloseError{Code: websocket.CloseGoingAway}, true},
		{&websocket.CloseError{Code: websocket.CloseInternalServerErr}, false},
		{&websocket.CloseError{Code: websocket.ClosePolicyViolation}, false},
		{io.ErrUnexpectedEOF, true},
		{fmt.Errorf("read: %w", syscall.ECONNRESET), true},
		{&net.OpError{Op: "read", Err: errors.New("timeout")}, true},
		{errors.New("connection closed"), true},
		{errors.New("failed to connect: HTTP 503"), true},
		{errors.New("failed to connect: HTTP 404"), false},
		{&sprites.APIError{StatusCode: 502}, true},
		{&sprites.APIError{StatusCode: 410}, false},
		{errors.New("exec failed: no such file"), false},
	} {
		assert.Equal(t, tc.drop, isConnectionDrop(tc.err), "%v", tc.err)
	}
}

func TestRemoteInputHandsOverBetweenConnections(t *testing.T) {
	src, w := io.Pipe()
	in := newRemoteInput(src)

	first, endFirst := in.conn()

	go func() { _, _ = w.Write([]byte("ab")) }()

	buf := make([]byte, 8)
	n, err := first.Read(buf)
	require.NoError(t, err)
	assert.Equal(t, "ab", string(buf[:n]))

	// A connection that is over stops reading, and leaves the rest to the
	// next one.
	endFirst()

	_, err = first.Read(buf)
	assert.ErrorIs(t, err, io.EOF)

	second, endSecond := in.conn()
	defer endSecond()

	go func() { _, _ = w.Write([]byte("cd")) }()

	n, err = second.Read(buf)
	require.NoError(t, err)
	assert.Equal(t, "cd", string(buf[:n]))

	// The end of the input ends it for the connection too.
	require.NoError(t, w.Close())

	_, err = second.Read(buf)
	assert.ErrorIs(t, err, io.EOF)
}
