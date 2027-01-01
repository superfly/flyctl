//go:build !windows

package agent

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/config"
)

// Ensure a silent local socket respects the connection budget and does
// not fall through from a canceled ping into daemon startup.
func TestEstablishSilentAgent(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "agent-test-")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "agent.sock")
	t.Setenv(SocketPathEnvKey, path)
	lis, err := net.Listen("unix", path)
	require.NoError(t, err)
	defer lis.Close()
	done := make(chan int64, 1)
	go func() {
		conn, err := lis.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		n, _ := io.Copy(io.Discard, conn)
		done <- n
	}()
	ctx, cancel := context.WithTimeout(config.NewContext(t.Context(), &config.Config{Tokens: tokens.Parse("")}), 350*time.Millisecond)
	defer cancel()
	_, err = Establish(ctx, nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	select {
	case n := <-done:
		require.Positive(t, n)
	case <-time.After(time.Second):
		t.Fatal("agent socket remains open")
	}
}
