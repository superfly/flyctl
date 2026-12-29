package agent

import (
	"context"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/agent/internal/proto"
)

// commandClient returns a client for an agent that reads one command, calls
// onCommand and closes the connection once onCommand returns.
func commandClient(t *testing.T, onCommand func(net.Conn)) *Client {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })

	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		if _, err := proto.Read(conn); err == nil {
			onCommand(conn)
		}
	}()

	client := newClient("tcp", listener.Addr().String())
	client.agentRefusedTokens = true

	return client
}

// waitForHangup blocks until the client closes its end.
func waitForHangup(conn net.Conn) {
	_, _ = conn.Read(make([]byte, 1))
}

type interruptCause struct{}

func (interruptCause) Error() string        { return os.Interrupt.String() + " signal received" }
func (interruptCause) Is(target error) bool { return target == context.Canceled }

func TestCommandReportsInterrupt(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	client := commandClient(t, func(conn net.Conn) {
		cancel(interruptCause{})
		waitForHangup(conn)
	})

	err := client.Probe(ctx, "acme", "")
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, net.ErrClosed)
}

func TestCommandReportsDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	client := commandClient(t, waitForHangup)

	err := client.Probe(ctx, "acme", "")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, net.ErrClosed)
}

func TestCommandReportsAgentHangup(t *testing.T) {
	client := commandClient(t, func(net.Conn) {})

	require.ErrorIs(t, client.Probe(t.Context(), "acme", ""), io.EOF)
}
