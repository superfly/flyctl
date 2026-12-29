package sprites

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func noticeSlowStartAfter(t *testing.T, delay time.Duration) {
	t.Helper()

	original := slowStartDelay
	slowStartDelay = delay

	t.Cleanup(func() { slowStartDelay = original })
}

func TestConsoleNoticesSlowStart(t *testing.T) {
	const notice = "Still connecting to sprite dev. One that hasn't been used in a while can take a minute or more to start.\n"

	cases := []struct {
		name       string
		term       string
		startDelay time.Duration
		stderrTTY  bool
		want       string
	}{
		{"slow to connect", "xterm-256color", 300 * time.Millisecond, true, notice},
		{"slow to take the terminfo entry", "ghostly", 300 * time.Millisecond, true, notice},
		{"fast", "xterm-256color", 0, true, ""},
		{"stderr redirected", "xterm-256color", 300 * time.Millisecond, false, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// A fast start must not come near the delay on a busy machine.
			noticeSlowStartAfter(t, 50*time.Millisecond)
			if tc.startDelay == 0 {
				noticeSlowStartAfter(t, 5*time.Second)
			}

			terminfo := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(terminfo, "g"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(terminfo, "g", "ghostly"), []byte("entry"), 0o644))
			t.Setenv("TERMINFO", terminfo)

			api := newSpritesAPI(t)
			api.addSprite("dev")
			api.startDelay = tc.startDelay
			api.exec = func(c *execConn) {
				c.stdout("prompt$ ")
				c.exit(0)
			}

			e := newEnv(t, newConsole(), "--sprite", "dev")
			e.ios.SetStderrTTY(tc.stderrTTY)
			t.Setenv("TERM", tc.term)

			keys, typing := io.Pipe()
			defer typing.Close() //nolint:errcheck

			atTerminal(t, &fakeTerminal{input: keys, rows: 40, cols: 120})

			require.NoError(t, runConsole(e.ctx, api.session()))
			assert.Equal(t, tc.want, e.errOut.String())
			assert.Equal(t, "prompt$ ", e.out.String(), "the notice stays out of the session's output")
		})
	}
}

func TestExecNoticesSlowStart(t *testing.T) {
	noticeSlowStartAfter(t, 50*time.Millisecond)

	api := newSpritesAPI(t)
	api.addSprite("dev")
	api.startDelay = 300 * time.Millisecond

	e := newEnv(t, newExec(), "--sprite", "dev", "true")
	e.ios.SetStderrTTY(true)

	require.NoError(t, runExec(e.ctx, api.session()))
	assert.Contains(t, e.errOut.String(), "Still connecting to sprite dev.")
}

// An upload before the command may be what starts the sprite.
func TestExecNoticesSlowStartWhileUploading(t *testing.T) {
	noticeSlowStartAfter(t, 50*time.Millisecond)

	api := newSpritesAPI(t)
	sp := api.addSprite("dev")
	api.startDelay = 300 * time.Millisecond

	local := filepath.Join(t.TempDir(), "setup.sh")
	require.NoError(t, os.WriteFile(local, []byte("true"), 0o644))

	e := newEnv(t, newExec(), "--sprite", "dev", "--file", local+":/tmp/setup.sh", "true")
	e.ios.SetStderrTTY(true)

	require.NoError(t, runExec(e.ctx, api.session()))
	assert.Contains(t, sp.files, "/tmp/setup.sh")
	assert.True(t, strings.HasPrefix(e.errOut.String(), "Still connecting to sprite dev."), e.errOut.String())
}

// The terminal is made raw after stop, so nothing may be printed past it.
func TestNoticeSlowStartStops(t *testing.T) {
	noticeSlowStartAfter(t, time.Millisecond)

	e := newEnv(t, newConsole())
	e.ios.SetStderrTTY(true)

	for range 50 {
		stop := noticeSlowStart(e.ios, "dev")
		time.Sleep(time.Millisecond)
		stop()

		before := bytes.Clone(e.errOut.Bytes())

		time.Sleep(time.Millisecond)
		stop()
		assert.Equal(t, string(before), e.errOut.String())
	}
}
