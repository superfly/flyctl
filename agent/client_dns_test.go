package agent

import (
	"context"
	"net"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/agent/internal/proto"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/iostreams"
)

func TestWaitForDNSPollsSerializedMissingHost(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })

	attempts := new(atomic.Int32)
	go func() {
		for _, reply := range [][]string{{"err", ErrNoSuchHost.Error()}, {"ok", "fdaa::1"}} {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_, err = proto.Read(conn)
			if err == nil {
				attempts.Add(1)
				err = proto.Write(conn, reply[0], reply[1:]...)
			}
			_ = conn.Close()
			if err != nil {
				return
			}
		}
	}()

	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	fs.Bool("quiet", false, "")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ios, _, _, _ := iostreams.Test()
	ios.SetProgressIndicatorEnabled(true)
	ctx = flag.NewContext(iostreams.NewContext(ctx, ios), fs)
	client := newClient("tcp", listener.Addr().String())
	client.agentRefusedTokens = true

	// Observe the indicator on each resolve before the client connects.
	var progress []bool
	client.dialer.ControlContext = func(context.Context, string, string, syscall.RawConn) error {
		progress = append(progress, ios.HasProgressIndicator())

		return nil
	}

	require.NoError(t, client.WaitForDNS(ctx, &dialer{}, "acme", "example.internal", ""))
	require.EqualValues(t, 2, attempts.Load())
	require.Equal(t, []bool{true, true}, progress)
	require.False(t, ios.HasProgressIndicator())
}

func TestWaitForDNSReturnsMissingHostAfterDeadline(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })

	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err = proto.Read(conn); err == nil {
			_ = proto.Write(conn, "err", ErrNoSuchHost.Error())
		}
	}()

	ctx, cancel := waitForDNSTestContext(t, 5*time.Second)
	defer cancel()
	ios, _, _, _ := iostreams.Test()
	ios.SetProgressIndicatorEnabled(true)
	ctx = iostreams.NewContext(ctx, ios)
	require.NoError(t, flag.FromContext(ctx).Set("quiet", "false"))
	client := newClient("tcp", listener.Addr().String())
	client.agentRefusedTokens = true

	// The only reply must arrive before the deadline, which then ends the
	// pause before a second request. 100ms was too short on a slow runner.
	require.ErrorIs(t, client.waitForDNS(ctx, &dialer{}, "acme", "missing.internal", "", time.Second, 2*time.Second), ErrNoSuchHost)
	require.False(t, ios.HasProgressIndicator())
}

func TestWaitForDNSReturnsDeadlineWhenResolveNeverResponds(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })

	ctx, cancel := waitForDNSTestContext(t, 5*time.Second)
	defer cancel()
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = proto.Read(conn)
		<-t.Context().Done()
	}()

	client := newClient("tcp", listener.Addr().String())
	client.agentRefusedTokens = true

	err = client.waitForDNS(ctx, &dialer{}, "acme", "missing.internal", "", 100*time.Millisecond, time.Second)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, ErrNoSuchHost)
}

func TestWaitForDNSReturnsDeadlineWhenResolveStallsAfterMissingHost(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })

	ctx, cancel := waitForDNSTestContext(t, 5*time.Second)
	defer cancel()
	secondRequestRead := make(chan struct{})
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		if _, err = proto.Read(conn); err == nil {
			_ = proto.Write(conn, "err", ErrNoSuchHost.Error())
		}
		_ = conn.Close()

		conn, err = listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err = proto.Read(conn); err == nil {
			close(secondRequestRead)
		}
		<-t.Context().Done()
	}()

	client := newClient("tcp", listener.Addr().String())
	client.agentRefusedTokens = true

	err = client.waitForDNS(ctx, &dialer{}, "acme", "missing.internal", "", time.Second, 10*time.Millisecond)
	select {
	case <-secondRequestRead:
	default:
		require.Fail(t, "second DNS request was not read before the wait deadline")
	}
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, ErrNoSuchHost)
}

func TestWaitForDNSPreservesCancellationDuringResolve(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })

	ctx, cancel := waitForDNSTestContext(t, 5*time.Second)
	requestRead := make(chan struct{})
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err = proto.Read(conn); err == nil {
			close(requestRead)
			<-ctx.Done()
		}
	}()

	go func() {
		<-requestRead
		cancel()
	}()
	client := newClient("tcp", listener.Addr().String())
	client.agentRefusedTokens = true

	require.ErrorIs(t, client.WaitForDNS(ctx, &dialer{}, "acme", "example.internal", ""), context.Canceled)
}

func waitForDNSTestContext(t *testing.T, timeout time.Duration) (context.Context, context.CancelFunc) {
	t.Helper()
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	fs.Bool("quiet", true, "")
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	return flag.NewContext(iostreams.NewContext(ctx, &iostreams.IOStreams{}), fs), cancel
}
