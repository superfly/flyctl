package proxy

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// failingListener fails its first Accepts with failErr, then reports itself
// closed.
type failingListener struct {
	net.Listener
	failures int32
	calls    atomic.Int32
	failErr  error
}

func (l *failingListener) Accept() (net.Conn, error) {
	if l.calls.Add(1) <= l.failures {
		return nil, l.failErr
	}

	return nil, net.ErrClosed
}

func (l *failingListener) Close() error   { return nil }
func (l *failingListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

func TestProxyServerRetriesFailedAccept(t *testing.T) {
	// A passing error such as EMFILE doesn't end the proxy or panic on the
	// nil connection: it keeps accepting until the listener is closed.
	l := &failingListener{failures: 3, failErr: syscall.EMFILE}
	var errOut bytes.Buffer
	err := (&Server{Listener: l, ErrOut: &errOut}).ProxyServer(context.Background())
	require.ErrorIs(t, err, net.ErrClosed)
	require.EqualValues(t, 4, l.calls.Load())
	// Said once per run of failures, not on every retry.
	require.Equal(t, 1, strings.Count(errOut.String(), "can't accept connections"), errOut.String())
}

func TestProxyServerStopsRetryingOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	l := &failingListener{failures: 1 << 30, failErr: errors.New("boom")}

	done := make(chan error, 1)
	go func() { done <- (&Server{Listener: l}).ProxyServer(ctx) }()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("ProxyServer kept retrying after its context was canceled")
	}
}

func TestNextAcceptRetryDelay(t *testing.T) {
	require.Equal(t, 5*time.Millisecond, nextAcceptRetryDelay(0))
	require.Equal(t, 10*time.Millisecond, nextAcceptRetryDelay(5*time.Millisecond))
	require.Equal(t, time.Second, nextAcceptRetryDelay(800*time.Millisecond))
}

func TestProxyServerGivesUpOnLastingFailure(t *testing.T) {
	orig := acceptGiveUpAfter
	t.Cleanup(func() { acceptGiveUpAfter = orig })
	acceptGiveUpAfter = 50 * time.Millisecond

	l := &failingListener{failures: 1 << 30, failErr: syscall.EINVAL}
	err := (&Server{Listener: l}).ProxyServer(context.Background())
	require.ErrorIs(t, err, syscall.EINVAL)
	require.ErrorContains(t, err, "proxy stopped")
}
