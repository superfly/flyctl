//go:build !windows

package sprites

import (
	"fmt"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestProxyEndsBridgesOnSIGHUP(t *testing.T) {
	// ssh sends its ProxyCommand SIGHUP when it exits, and so does a closed
	// terminal. The proxy has to stop as for Ctrl+C, ending each bridge,
	// rather than die and leave them running in the sprite.
	started, ended := make(chan struct{}), make(chan struct{})
	api, _ := newBridgeAPI(t, func(c *execConn, _, _ string) {
		c.stdout(".")
		close(started)
		c.readStdin()
		close(ended)
		c.exit(0)
	})

	local := freePort(t)
	e := newEnv(t, newProxy(), "--sprite", "dev", fmt.Sprint(local))

	done := make(chan error, 1)
	go func() { done <- runProxy(e.ctx, api.session()) }()

	conn := dialEventually(t, local)
	defer conn.Close() //nolint:errcheck

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("no bridge started for the connection")
	}

	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGHUP))

	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the bridge's stdin did not end on SIGHUP")
	}

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the proxy did not stop on SIGHUP")
	}
}
