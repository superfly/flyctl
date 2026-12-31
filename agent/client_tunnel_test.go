package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	getsentry "github.com/getsentry/sentry-go"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/agent/internal/proto"
	"github.com/superfly/flyctl/internal/flyerr"
)

const timedOutProbe = `Error contacting Fly.io API when probing "acme": timed out (context deadline exceeded)`
const timedOutDNSProbe = `Error contacting Fly.io API when probing "acme": read tcp [fdaa::1]:23099->[fdaa::3]:53: i/o timeout`
const timedOutDNSDial = `Error contacting Fly.io API when probing "acme": dial: i/o timeout`

func probeClient(t *testing.T, replies ...string) (*Client, *atomic.Int32) {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })

	attempts := new(atomic.Int32)
	go func() {
		for _, reply := range replies {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_, err = proto.Read(conn)
			if err == nil {
				attempts.Add(1)
				if reply == "" {
					err = proto.Write(conn, "ok")
				} else {
					err = proto.Write(conn, "err", reply)
				}
			}
			_ = conn.Close()
			if err != nil {
				return
			}
		}
	}()

	client := newClient("tcp", listener.Addr().String())
	client.agentRefusedTokens = true

	return client, attempts
}

func TestCanceledAgentSocket(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithTimeout(t.Context(), 0)
	defer stop()
	failed, fail := context.WithCancelCause(t.Context())
	fail(errors.New("tunnel failed"))
	mixed, stopMixed := context.WithCancelCause(t.Context())
	stopMixed(errors.Join(context.Canceled, errors.New("tunnel failed")))

	require.ErrorIs(t, tunnelCommandError(expired, net.ErrClosed), context.DeadlineExceeded)
	for _, other := range []context.Context{t.Context(), failed, mixed} {
		require.Equal(t, net.ErrClosed, tunnelCommandError(other, net.ErrClosed))
	}

	for _, err := range []error{net.ErrClosed, &net.OpError{Op: "read", Err: net.ErrClosed}, &net.OpError{Op: "write", Err: net.ErrClosed}} {
		got := tunnelCommandError(ctx, err)
		require.ErrorIs(t, got, err)
		require.True(t, flyerr.IsExpected(got))
	}
	for _, err := range []error{
		io.EOF,
		&net.OpError{Op: "dial", Err: net.ErrClosed},
		&net.OpError{Op: "read", Err: context.DeadlineExceeded},
		errors.New(net.ErrClosed.Error()),
		errors.Join(net.ErrClosed, errors.New("agent failed")),
	} {
		require.Equal(t, err, tunnelCommandError(ctx, err))
		require.Equal(t, err, tunnelCommandError(expired, err))
	}
}

func TestCaptureErrorCallerLimit(t *testing.T) {
	limit := fmt.Errorf("connecting log stream: %w", context.DeadlineExceeded)
	dial := &net.OpError{Op: "dial", Err: context.DeadlineExceeded}
	for _, tt := range []struct {
		name         string
		cause, err   error
		live         bool
		wantReported int
	}{
		{name: "expected limit", cause: flyerr.Expected(limit), err: context.DeadlineExceeded},
		{name: "expected limit, wrapped error", cause: flyerr.Expected(limit), err: dial},
		{name: "expected limit, agent failure", cause: flyerr.Expected(limit), err: errors.New(timedOutProbe), wantReported: 1},
		{name: "expected limit not reached", cause: flyerr.Expected(limit), err: dial, live: true, wantReported: 1},
		{name: "other limit", cause: limit, err: context.DeadlineExceeded, wantReported: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reported := 0
			client, err := getsentry.NewClient(getsentry.ClientOptions{BeforeSend: func(*getsentry.Event, *getsentry.EventHint) *getsentry.Event {
				reported++

				return nil
			}})
			require.NoError(t, err)
			hub := getsentry.CurrentHub()
			previous := hub.Client()
			hub.BindClient(client)
			defer hub.BindClient(previous)

			timeout := time.Duration(0)
			if tt.live {
				timeout = time.Hour
			}
			ctx, cancel := context.WithTimeoutCause(t.Context(), timeout, tt.cause)
			defer cancel()

			captureError(ctx, tt.err, "agent-remote", "acme", "acme-app")
			require.Equal(t, tt.wantReported, reported)
		})
	}
}

func TestWaitForTunnelRetriesTimedOutProbe(t *testing.T) {
	for _, tt := range []struct {
		name       string
		probeError string
	}{
		{name: "deadline", probeError: timedOutProbe},
		{name: "DNS read", probeError: timedOutDNSProbe},
		{name: "DNS dial", probeError: timedOutDNSDial},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client, attempts := probeClient(t, tt.probeError, "")
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()

			require.NoError(t, client.WaitForTunnel(ctx, "acme", ""))
			require.EqualValues(t, 2, attempts.Load())
		})
	}
}

func TestWaitForTunnelRetriesTimedOutProbeOnce(t *testing.T) {
	for _, tt := range []struct{ name, probeError string }{
		{name: "deadline", probeError: timedOutProbe},
		{name: "DNS dial", probeError: timedOutDNSDial},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client, attempts := probeClient(t, tt.probeError, tt.probeError)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()

			err := client.WaitForTunnel(ctx, "acme", "")
			require.ErrorContains(t, err, tt.probeError)
			require.EqualValues(t, 2, attempts.Load())
		})
	}
}

func TestWaitForTunnelDoesNotRetryPermanentProbeError(t *testing.T) {
	client, attempts := probeClient(t, `Error contacting Fly.io API when probing "acme": network is unreachable`)

	err := client.WaitForTunnel(t.Context(), "acme", "")
	require.ErrorContains(t, err, "network is unreachable")
	require.EqualValues(t, 1, attempts.Load())
}

func TestTimedOutTunnelProbe(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "deadline", err: errors.New(timedOutProbe), want: true},
		{name: "DNS read", err: errors.New(timedOutDNSProbe), want: true},
		{name: "DNS dial", err: errors.New(timedOutDNSDial), want: true},
		{name: "unrelated DNS dial", err: errors.New(`dial: i/o timeout`)},
		{name: "permanent DNS dial", err: errors.New(`Error contacting Fly.io API when probing "acme": dial: connection refused`)},
		{name: "aborted DNS connect", err: errors.New(`Error contacting Fly.io API when probing "acme": connect tcp [fdaa::3]:53: operation aborted`)},
		{name: "caller deadline", err: context.DeadlineExceeded},
		{name: "canceled", err: context.Canceled},
		{name: "other probe error", err: errors.New(`Error contacting Fly.io API when probing "acme": network is unreachable`)},
		{name: "unrelated I/O timeout", err: errors.New(`read tcp [fdaa::1]:23099->[fdaa::3]:53: i/o timeout`)},
		{name: "nil"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, isTimedOutTunnelProbe(tt.err))
		})
	}
}
