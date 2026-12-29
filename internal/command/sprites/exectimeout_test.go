package sprites

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sprites "github.com/superfly/sprites-go"

	"github.com/superfly/flyctl/internal/flyerr"
)

func TestExecTimeoutStopsCommand(t *testing.T) {
	original := timeoutKillGrace
	timeoutKillGrace = 50 * time.Millisecond
	t.Cleanup(func() { timeoutKillGrace = original })

	api := newSpritesAPI(t)
	api.addSprite("dev")

	var signals atomic.Value

	api.exec = func(c *execConn) {
		c.stdout("started\n")

		var got []string
		for _, kind := range []string{"signal", "signal"} {
			if msg := c.waitControl(kind); msg != nil {
				got = append(got, msg["signal"].(string))
			}
		}
		signals.Store(strings.Join(got, ","))

		c.exit(137)
	}

	e := newEnv(t, newExec(), "--sprite", "dev", "--no-stdin", "--timeout", "100ms", "sleep", "600")
	err := runExec(e.ctx, api.session())

	assert.Equal(t, timeoutExitCode, exitCode(t, err))
	assert.Equal(t, "started\n", e.out.String())
	assert.Contains(t, e.errOut.String(), "the command timed out after 100ms and was stopped")
	assert.Equal(t, "TERM,KILL", signals.Load(), "TERM first, then KILL when it keeps running")
}

func TestExecTimeoutNotReachedKeepsExitStatus(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("dev")

	api.exec = func(c *execConn) { c.exit(3) }

	e := newEnv(t, newExec(), "--sprite", "dev", "--no-stdin", "--timeout", "1m", "false")
	err := runExec(e.ctx, api.session())

	assert.Equal(t, 3, exitCode(t, err))
	assert.Empty(t, e.errOut.String())
}

func TestExecTimeoutMustBePositive(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("dev")

	e := newEnv(t, newExec(), "--sprite", "dev", "--timeout", "0s", "true")
	err := runExec(e.ctx, api.session())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --timeout 0s")
}

func TestTimeoutResult(t *testing.T) {
	e := newEnv(t, newExec())

	// A command that finished before it could be stopped keeps its result.
	err := timeoutResult(e.ios, time.Second, timeoutOutcome{finished: true, exited: true, err: &sprites.ExitError{Code: 2}})
	assert.Equal(t, 2, exitCode(t, err))
	assert.Empty(t, e.errOut.String())

	err = timeoutResult(e.ios, time.Second, timeoutOutcome{})
	assert.Equal(t, timeoutExitCode, exitCode(t, err))
	assert.Contains(t, e.errOut.String(), "may still be running")
}

// A connection that drops while the timed-out command is being stopped is
// not the command exiting: KILL still follows, by session ID, and the result
// says its fate is unknown.
func TestExecTimeoutConnectionDropsWhileStopping(t *testing.T) {
	original := timeoutKillGrace
	timeoutKillGrace = 50 * time.Millisecond
	t.Cleanup(func() { timeoutKillGrace = original })
	fastReconnects(t, 5*time.Second)

	api := newSpritesAPI(t)
	sp := api.addSprite("dev")
	// The sprite still lists the session: TERM did not stop it.
	sp.sessions = []map[string]any{{"id": "12", "command": "sleep 600"}}
	sp.keepSessions = true

	api.exec = func(c *execConn) {
		c.sessionInfo("12")
		c.stdout("started\n")
		c.waitControl("signal")
		c.drop(websocket.CloseServiceRestart)
	}

	e := newEnv(t, newExec(), "--sprite", "dev", "--no-stdin", "--timeout", "100ms", "sleep", "600")
	err := runExec(e.ctx, api.session())

	assert.Equal(t, timeoutExitCode, exitCode(t, err))
	assert.Contains(t, e.errOut.String(), "was sent TERM and KILL, but the connection was down, so whether it stopped is not known")
	assert.NotContains(t, e.errOut.String(), "and was stopped")

	api.mu.Lock()
	defer api.mu.Unlock()
	require.Len(t, sp.killed, 1)
	assert.Contains(t, sp.killed[0], "signal=KILL")
}

// --timeout still applies while a dropped connection is being reattached.
func TestExecTimeoutWhileReattaching(t *testing.T) {
	original := timeoutKillGrace
	timeoutKillGrace = 20 * time.Millisecond
	t.Cleanup(func() { timeoutKillGrace = original })
	fastReconnects(t, 30*time.Second)

	api := newSpritesAPI(t)
	sp := api.addSprite("dev")
	sp.sessions = []map[string]any{{"id": "12", "command": "sleep 600"}}
	sp.keepSessions = true

	api.exec = func(c *execConn) {
		c.sessionInfo("12")
		setFailExec(api, 1_000_000, 503)
		c.drop(websocket.CloseServiceRestart)
	}

	e := newEnv(t, newExec(), "--sprite", "dev", "--no-stdin", "--timeout", "200ms", "sleep", "600")

	start := time.Now()
	err := runExec(e.ctx, api.session())

	assert.Equal(t, timeoutExitCode, exitCode(t, err))
	assert.Less(t, time.Since(start), 5*time.Second, "the timeout is not held up by reattaching")
	assert.Contains(t, e.errOut.String(), "whether it stopped is not known")

	api.mu.Lock()
	defer api.mu.Unlock()
	require.Len(t, sp.killed, 2)
	assert.Contains(t, sp.killed[0], "signal=TERM")
	assert.Contains(t, sp.killed[1], "signal=KILL")
}

// With the connection down, a command that TERM stopped is reported as
// stopped, once the sprite no longer lists its session, and gets no KILL.
func TestExecTimeoutWithoutConnectionSeesSessionEnd(t *testing.T) {
	original := timeoutKillGrace
	timeoutKillGrace = 20 * time.Millisecond
	t.Cleanup(func() { timeoutKillGrace = original })
	fastReconnects(t, 30*time.Second)

	api := newSpritesAPI(t)
	sp := api.addSprite("dev")
	// Listed until TERM ends it.
	sp.sessions = []map[string]any{{"id": "12", "command": "sleep 600"}}

	api.exec = func(c *execConn) {
		c.sessionInfo("12")
		setFailExec(api, 1_000_000, 503)
		c.drop(websocket.CloseServiceRestart)
	}

	e := newEnv(t, newExec(), "--sprite", "dev", "--no-stdin", "--timeout", "200ms", "sleep", "600")
	err := runExec(e.ctx, api.session())

	assert.Equal(t, timeoutExitCode, exitCode(t, err))
	assert.Contains(t, e.errOut.String(), "the command timed out after 200ms and was stopped")
	assert.NotContains(t, e.errOut.String(), "Could not send")

	api.mu.Lock()
	defer api.mu.Unlock()
	require.Len(t, sp.killed, 1)
	assert.Contains(t, sp.killed[0], "signal=TERM")
}

// A session that ended on its own while the connection was down is not
// signalled, and its result is reported as unknown.
func TestExecTimeoutWithoutConnectionSessionAlreadyEnded(t *testing.T) {
	original := timeoutKillGrace
	timeoutKillGrace = 20 * time.Millisecond
	t.Cleanup(func() { timeoutKillGrace = original })
	fastReconnects(t, 30*time.Second)

	api := newSpritesAPI(t)
	sp := api.addSprite("dev")

	api.exec = func(c *execConn) {
		c.sessionInfo("12")
		setFailExec(api, 1_000_000, 503)
		c.drop(websocket.CloseServiceRestart)
	}

	e := newEnv(t, newExec(), "--sprite", "dev", "--no-stdin", "--timeout", "200ms", "job")
	err := runExec(e.ctx, api.session())

	require.ErrorContains(t, err, "session ended while the connection was down, by the 200ms timeout, so its exit status is not known")
	var exitErr *flyerr.ExitCodeError
	assert.False(t, errors.As(err, &exitErr), "not the timeout's exit status")

	api.mu.Lock()
	defer api.mu.Unlock()
	assert.Empty(t, sp.killed)
}
