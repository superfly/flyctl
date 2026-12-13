package sprites

import (
	"context"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newBridgeAPI returns a fake API with one Sprites 2 sprite, "dev", whose
// exec answers execBridgeScript commands with bridge, given the host and
// port asked for. It fails the test on any other command.
func newBridgeAPI(t *testing.T, bridge func(c *execConn, host, port string)) (*spritesAPI, *fakeSprite) {
	t.Helper()

	api := newSpritesAPI(t)
	sp := api.addSprite("dev")
	sp.info["backend"] = "sprites_2"

	api.exec = func(c *execConn) {
		args := c.query["cmd"]
		if len(args) != 6 || args[0] != "bash" || args[1] != "-c" || args[2] != execBridgeScript || args[3] != "bridge" {
			assert.Fail(t, "unexpected command", "%q", args)
			c.exit(127)

			return
		}

		bridge(c, args[4], args[5])
	}

	return api, sp
}

// assertNoProxyEndpoint checks that nothing used the proxy endpoint, which
// Sprites 2 doesn't have.
func assertNoProxyEndpoint(t *testing.T, api *spritesAPI) {
	t.Helper()

	for _, req := range api.requested() {
		assert.NotContains(t, req, "/proxy")
	}
}

// startProxy runs the proxy command with args in the background and returns
// a function that stops it and checks it stopped cleanly.
func startProxy(t *testing.T, api *spritesAPI, args ...string) (*testEnv, func()) {
	t.Helper()

	e := newEnv(t, newProxy(), append([]string{"--sprite", "dev"}, args...)...)
	ctx, cancel := context.WithCancel(e.ctx)

	done := make(chan error, 1)
	go func() { done <- runProxy(ctx, api.session()) }()

	return e, func() {
		cancel()

		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("proxy did not stop when cancelled")
		}
	}
}

// dialEventually connects to a local port once the proxy listens on it.
func dialEventually(t *testing.T, port int) net.Conn {
	t.Helper()

	var conn net.Conn

	require.Eventually(t, func() bool {
		var err error
		conn, err = net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))

		return err == nil
	}, 10*time.Second, 20*time.Millisecond)

	return conn
}

func TestProxyPortsOnSprites2(t *testing.T) {
	api, _ := newBridgeAPI(t, func(c *execConn, host, port string) {
		c.stdout(".")
		c.stdout(fmt.Sprintf("%s port %s", host, port))
		c.exit(0)
	})

	local := freePort(t)
	e, stop := startProxy(t, api, fmt.Sprintf("%d:5432", local))

	// Each connection gets a bridge of its own.
	for range 2 {
		conn := dialEventually(t, local)
		reply, err := io.ReadAll(conn)
		require.NoError(t, err)
		assert.Equal(t, "localhost port 5432", string(reply))
		_ = conn.Close()
	}

	stop()

	assert.Contains(t, e.out.String(), fmt.Sprintf("Forwarding 127.0.0.1:%d -> dev port 5432", local))
	assertNoProxyEndpoint(t, api)
}

func TestProxyPortsOnSprites2EndsTheBridgeWhenTheClientCloses(t *testing.T) {
	// Sprites 2 keeps a command running when its exec connection goes, so
	// the bridge has to be told to stop: its stdin ends, which ends the
	// script.
	ended := make(chan struct{})
	api, sp := newBridgeAPI(t, func(c *execConn, _, _ string) {
		c.stdout(".")
		c.readStdin()
		close(ended)
		c.exit(0)
	})

	local := freePort(t)
	_, stop := startProxy(t, api, fmt.Sprint(local))

	conn := dialEventually(t, local)
	_ = conn.Close()

	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the bridge's stdin did not end when the client closed")
	}

	stop()

	// A bridge that ended by itself needs no kill.
	api.mu.Lock()
	defer api.mu.Unlock()
	assert.Empty(t, sp.killed)
}

func TestProxyPortsOnSprites2KillsABridgeWhoseConnectionDropped(t *testing.T) {
	// The exec connection goes without an exit, so the command may still be
	// running in the sprite: the kill endpoint has to end it.
	api, sp := newBridgeAPI(t, func(c *execConn, _, _ string) {
		c.text(map[string]any{"type": "session_info", "session_id": "7"})
		c.stdout(".")
	})

	local := freePort(t)
	_, stop := startProxy(t, api, fmt.Sprint(local))
	defer stop()

	conn := dialEventually(t, local)
	reply, err := io.ReadAll(conn)
	require.NoError(t, err)
	assert.Empty(t, reply)

	require.Eventually(t, func() bool {
		api.mu.Lock()
		defer api.mu.Unlock()

		return slices.Contains(sp.killed, "7 signal=TERM")
	}, 10*time.Second, 20*time.Millisecond)
}

func TestProxyStdioOnSprites2(t *testing.T) {
	api, _ := newBridgeAPI(t, func(c *execConn, host, port string) {
		c.stdout(".")

		var input []byte
		for msg := range c.messages {
			input = append(input, msg.stdin...)
			if len(input) >= len("hello") {
				break
			}
		}

		c.stdout(fmt.Sprintf("%s from %s:%s", input, host, port))
		c.exit(0)
	})

	// The reply still arrives after stdin ends, as with the proxy endpoint.
	e := newEnv(t, newProxy(), "--sprite", "dev", "-W", "db:5432")
	e.ios.In = io.NopCloser(strings.NewReader("hello"))
	require.NoError(t, runProxy(e.ctx, api.session()))

	assert.Equal(t, "hello from db:5432", e.out.String())
	assertNoProxyEndpoint(t, api)
}

func TestProxyStdioOnSprites2ConnectFailure(t *testing.T) {
	api, _ := newBridgeAPI(t, func(c *execConn, _, _ string) {
		c.stderr("bridge: connect: Connection refused\nbridge: line 1: /dev/tcp/localhost/22: Connection refused\n")
		c.exit(1)
	})

	e := newEnv(t, newProxy(), "--sprite", "dev", "-W", "22")
	err := runProxy(e.ctx, api.session())

	require.EqualError(t, err, "failed to connect to :22 in sprite dev: connect: Connection refused")
}

func TestProxySSHPortForwardOnSprites2(t *testing.T) {
	api, _ := newBridgeAPI(t, func(c *execConn, host, port string) {
		c.stdout(".")

		buf := make([]byte, 4)
		for len(buf) > 0 {
			msg, ok := <-c.messages
			if !ok {
				return
			}

			buf = buf[copy(buf, msg.stdin):]
		}

		c.stdout(fmt.Sprintf("ping on %s:%s", host, port))
		c.exit(0)
	})

	conn, err := sshClient(t, api).Dial("tcp", "localhost:5432")
	require.NoError(t, err)

	_, err = conn.Write([]byte("ping"))
	require.NoError(t, err)

	reply, err := io.ReadAll(conn)
	require.NoError(t, err)
	assert.Equal(t, "ping on localhost:5432", string(reply))
	assertNoProxyEndpoint(t, api)
}

func TestProxySSHSessionHangsUpACommandStillRunning(t *testing.T) {
	// When the client goes away mid-command, dropping the exec connection
	// would leave the command running in a Sprites 2 sprite. The session ends
	// it with SIGHUP, which an interactive shell, unlike SIGTERM, obeys.
	api := newSpritesAPI(t)
	sp := api.addSprite("dev")

	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	api.exec = func(c *execConn) {
		c.text(map[string]any{"type": "session_info", "session_id": "9"})
		c.stdout("ready\n")
		<-release
	}

	session, err := sshClient(t, api).NewSession()
	require.NoError(t, err)

	stdout, err := session.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, session.Start("sleep 600"))

	line := make([]byte, len("ready\n"))
	_, err = io.ReadFull(stdout, line)
	require.NoError(t, err)

	require.NoError(t, session.Close())

	require.Eventually(t, func() bool {
		api.mu.Lock()
		defer api.mu.Unlock()

		return slices.Contains(sp.killed, "9 signal=HUP")
	}, 10*time.Second, 20*time.Millisecond)
}

func TestProxySSHSessionLeavesAFinishedCommand(t *testing.T) {
	api := newSpritesAPI(t)
	sp := api.addSprite("dev")

	api.exec = func(c *execConn) {
		c.text(map[string]any{"type": "session_info", "session_id": "9"})
		c.exit(0)
	}

	session, err := sshClient(t, api).NewSession()
	require.NoError(t, err)
	require.NoError(t, session.Run("true"))
	_ = session.Close()

	// Give a stray kill time to arrive before checking there was none.
	time.Sleep(200 * time.Millisecond)

	api.mu.Lock()
	defer api.mu.Unlock()
	assert.Empty(t, sp.killed)
}
