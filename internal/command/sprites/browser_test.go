package sprites

import (
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordBrowser replaces the browser with one that records what it is asked
// to open.
func recordBrowser(t *testing.T) func() []string {
	t.Helper()

	var (
		mu     sync.Mutex
		opened []string
	)

	original := openBrowserURL
	openBrowserURL = func(u string) error {
		mu.Lock()
		defer mu.Unlock()

		opened = append(opened, u)

		return nil
	}

	t.Cleanup(func() { openBrowserURL = original })

	return func() []string {
		mu.Lock()
		defer mu.Unlock()

		return append([]string(nil), opened...)
	}
}

func TestBrowserMonitor(t *testing.T) {
	for _, tc := range []struct {
		name   string
		writes []string
		opened []string
		notice string
	}{
		{
			name:   "ST terminator",
			writes: []string{"before\033]9999;browser-open;https://example.com/a?b=c\033\\after"},
			opened: []string{"https://example.com/a?b=c"},
			notice: "Opening https://example.com/a?b=c in your browser",
		},
		{
			name:   "BEL terminator with ports",
			writes: []string{"\033]9999;browser-open;http://localhost:3000/cb;3000,8080\a"},
			opened: []string{"http://localhost:3000/cb"},
		},
		{
			name:   "split across reads",
			writes: []string{"x\033", "]99", "99;browser-", "open;https://exa", "mple.com\033", "\\y"},
			opened: []string{"https://example.com"},
		},
		{
			name:   "URL with a semicolon",
			writes: []string{"\033]9999;browser-open;https://example.com/p;x=1\a"},
			opened: []string{"https://example.com/p;x=1"},
		},
		{
			name:   "file URL refused",
			writes: []string{"\033]9999;browser-open;file:///etc/passwd\a"},
			notice: `Not opening "file:///etc/passwd"`,
		},
		{
			name:   "path refused",
			writes: []string{"\033]9999;browser-open;/home/sprite/index.html\a"},
			notice: "only http and https URLs are opened",
		},
		{
			name:   "other scheme refused",
			writes: []string{"\033]9999;browser-open;javascript:alert(1)\a"},
			notice: "only http and https URLs are opened",
		},
		{
			name:   "control characters refused and not echoed",
			writes: []string{"\033]9999;browser-open;https://example.com/\rhttps://evil.example\a"},
			notice: `Not opening "https://example.com/https://evil.example"`,
		},
		{
			name:   "other OSC ignored",
			writes: []string{"\033]0;title\a\033]8;;https://example.com\033\\link\033]8;;\033\\"},
		},
		{
			name:   "escape inside ends it",
			writes: []string{"\033]9999;browser-open;https://a.example\033[0m"},
		},
		{
			name:   "two in a row",
			writes: []string{"\033]9999;browser-open;https://a.example\a\033]9999;browser-open;https://b.example\a"},
			opened: []string{"https://a.example", "https://b.example"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opened := recordBrowser(t)

			var (
				mu      sync.Mutex
				notices []string
			)

			m := newBrowserMonitor(func(msg string) {
				mu.Lock()
				defer mu.Unlock()

				notices = append(notices, msg)
			})

			for _, w := range tc.writes {
				n, err := m.Write([]byte(w))
				require.NoError(t, err)
				assert.Equal(t, len(w), n)
			}

			if len(tc.opened) > 0 {
				require.Eventually(t, func() bool { return len(opened()) == len(tc.opened) }, 5*time.Second, 5*time.Millisecond)
				assert.ElementsMatch(t, tc.opened, opened())
			} else {
				time.Sleep(20 * time.Millisecond)
				assert.Empty(t, opened())
			}

			mu.Lock()
			defer mu.Unlock()

			if tc.notice != "" {
				assert.Contains(t, strings.Join(notices, "\n"), tc.notice)
			}

			// Every URL opened is shown.
			for _, u := range tc.opened {
				assert.Contains(t, strings.Join(notices, "\n"), "Opening "+u+" in your browser")
			}

			if len(tc.opened) == 0 && tc.notice == "" {
				assert.Empty(t, notices)
			}
		})
	}
}

func TestBrowserMonitorQuiet(t *testing.T) {
	opened := recordBrowser(t)

	m := newBrowserMonitor(func(string) {})
	m.quiet(time.Hour)

	_, _ = m.Write([]byte("\033]9999;browser-open;https://old.example\a"))
	time.Sleep(20 * time.Millisecond)
	assert.Empty(t, opened(), "a replayed request is not opened again")
}

func TestTTYSessionOpensBrowser(t *testing.T) {
	opened := recordBrowser(t)

	api := newSpritesAPI(t)
	api.addSprite("dev")

	keys, typing := io.Pipe()
	defer typing.Close() //nolint:errcheck

	atTerminal(t, &fakeTerminal{input: keys, rows: 24, cols: 80})

	api.exec = func(c *execConn) {
		c.stdout("login: \033]9999;browser-open;https://auth.exam")
		c.stdout("ple/login\033\\done")
		c.exit(0)
	}

	e := newEnv(t, newExec(), "--sprite", "dev", "--tty", "gh", "auth", "login")
	require.NoError(t, runExec(e.ctx, api.session()))

	require.Eventually(t, func() bool { return len(opened()) == 1 }, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, []string{"https://auth.example/login"}, opened())
	assert.Contains(t, e.errOut.String(), "Opening https://auth.example/login in your browser")

	// The output itself reaches the terminal unchanged.
	assert.Contains(t, e.out.String(), "login: \033]9999;browser-open;https://auth.example/login\033\\done")
}

func TestNonTTYSessionDoesNotOpenBrowser(t *testing.T) {
	opened := recordBrowser(t)

	api := newSpritesAPI(t)
	api.addSprite("dev")

	api.exec = func(c *execConn) {
		c.stdout("\033]9999;browser-open;https://example.com\a")
		c.exit(0)
	}

	e := newEnv(t, newExec(), "--sprite", "dev", "--no-stdin", "cat", "log")
	require.NoError(t, runExec(e.ctx, api.session()))

	time.Sleep(20 * time.Millisecond)
	assert.Empty(t, opened())
}
