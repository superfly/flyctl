package wg

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http/httptrace"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// Like a proxy, the test dialer can route the name without local DNS.
func TestConnectWSLeavesResolutionToDialer(t *testing.T) {
	endpoint, attempts := reconnectGateway(t, 0)
	const host = "localhost"
	directRoutes.Store(host, endpoint)
	defer directRoutes.Delete(host)
	defer directDials.Delete(host)
	var lookups atomic.Int32
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) { lookups.Add(1) },
	})
	tunnel, err := ConnectWS(ctx, cancelTestPeer(t, host))
	require.NoError(t, err)
	defer tunnel.Close()
	require.Zero(t, lookups.Load())
	require.Len(t, attempts(), 1)
	require.Equal(t, "wss://"+host, tunnel.Status().Endpoint)
}

func TestLegacyGatewayDNSRetry(t *testing.T) {
	const gateway = "gateway.test"
	temporary := &net.DNSError{Name: gateway, IsTemporary: true, Err: "server misbehaving"}
	again := &net.DNSError{Name: gateway, IsTemporary: true}
	notFound := &net.DNSError{Name: gateway, IsNotFound: true}
	permanent := &net.DNSError{Name: gateway, Err: temporary.Err}
	timeout := &net.DNSError{Name: gateway, IsTemporary: true, IsTimeout: true}
	other := &net.DNSError{Name: "other.test", IsTemporary: true}

	for _, tc := range []struct {
		name                string
		answers             []error
		want                error
		proxy, redirect     bool
		budget, cancelAfter time.Duration
	}{
		{name: "recovers", answers: []error{temporary, nil}},
		{name: "persistent", answers: []error{temporary, again}, want: again},
		{name: "timeout", answers: []error{timeout}, want: timeout},
		{name: "other host", answers: []error{other}, want: other},
		{name: "not found", answers: []error{notFound}, want: notFound},
		{name: "permanent", answers: []error{permanent}, want: permanent},
		{name: "proxy", answers: []error{temporary}, proxy: true, want: temporary},
		{name: "redirect", answers: []error{temporary}, redirect: true, want: temporary},
		{name: "short deadline", answers: []error{temporary}, budget: time.Second, want: temporary},
		{name: "earlier deadline", answers: []error{temporary, nil}, budget: 1500 * time.Millisecond},
		{name: "canceled", answers: []error{temporary}, cancelAfter: 50 * time.Millisecond, want: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.budget > 0 {
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, tc.budget)
					defer stop()
				}
				if tc.cancelAfter > 0 {
					time.AfterFunc(tc.cancelAfter, cancel)
				}
				deadline, _ := ctx.Deadline()
				ctx, tr := WithTunnelTrace(ctx, testTraceparent)
				start := time.Now()
				calls := 0
				err := connectLegacyGateway(ctx, gateway, func(ctx context.Context) error {
					require.Less(t, calls, len(tc.answers), "unexpected extra attempt")
					cause := tc.answers[calls]
					calls++
					got, _ := ctx.Deadline()
					if calls > 1 {
						require.Greater(t, time.Since(start), time.Second)
						if limit := time.Now().Add(time.Second); deadline.IsZero() || limit.Before(deadline) {
							deadline = limit
						}
					}
					require.Equal(t, deadline, got)
					hooks := httptrace.ContextClientTrace(ctx)
					host := gateway
					if tc.proxy {
						host = "proxy.test"
					}
					if tc.redirect {
						hooks.GotConn(httptrace.GotConnInfo{})
					}
					hooks.DNSStart(httptrace.DNSStartInfo{Host: host})
					hooks.DNSDone(httptrace.DNSDoneInfo{Err: cause})
					if cause == nil {
						return nil
					}

					return fmt.Errorf("websocket: %w", &net.OpError{Op: "dial", Net: "tcp", Err: cause})
				})
				require.ErrorIs(t, err, tc.want)
				require.Equal(t, len(tc.answers), calls)
				if calls == 1 {
					require.Equal(t, tc.cancelAfter, time.Since(start))
				}
				if tc.proxy || tc.redirect {
					require.Zero(t, tr.EndpointLookup)
					require.Nil(t, tr.EndpointFailure)
					return
				}
				last := tc.answers[calls-1]
				require.Equal(t, last != nil, tr.EndpointLookup.Failed)
				if last == nil {
					require.Nil(t, tr.EndpointFailure)
				} else {
					require.Equal(t, endpointLookupFailure(last, true), tr.EndpointFailure)
				}
			})
		})
	}
}

// The HTTP transport detaches its dial from the request. Cancel during
// setup and check that the dial stops too, even if the gateway stays silent.
func TestCancelGatewayDial(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		TLSHandshakeStart: cancel,
		TLSHandshakeDone:  func(_ tls.ConnectionState, err error) { done <- err },
	})
	_, err = dialGatewayWebsocket(ctx, t.Context(), listener.Addr().String(), "", false, "")
	require.ErrorIs(t, err, context.Canceled)
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("dial still running after cancellation")
	}
}
