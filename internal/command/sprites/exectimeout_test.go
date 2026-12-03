package sprites

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sprites "github.com/superfly/sprites-go"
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
