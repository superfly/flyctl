package command

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/flyerr"
)

func TestLookupTimeout(t *testing.T) {
	dial := func(code syscall.Errno) error {
		return &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connectex", code)}
	}
	const endpoint = "https://api.machines.dev/v1/apps/example"
	timeout := dial(10060)
	req := &url.Error{Op: "Get", URL: endpoint, Err: timeout}
	err := fmt.Errorf("get app: %w", req)
	got := WithLookupTimeout(t.Context(), "app", err)
	require.ErrorIs(t, got, timeout)
	require.EqualError(t, got, err.Error())
	require.Contains(t, flyerr.GetErrorSuggestion(got), "TCP connection timed out during the app lookup")
	require.Contains(t, flyerr.GetErrorSuggestion(got), "Test-NetConnection api.machines.dev -Port 443")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.Same(t, err, WithLookupTimeout(ctx, "app", err))

	for _, cause := range []error{
		context.Canceled, context.DeadlineExceeded, io.EOF, dial(10061),
		&net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{IsTimeout: true}},
		&net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connectex", os.ErrDeadlineExceeded)},
		&net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded},
		x509.UnknownAuthorityError{}, errors.New("net/http: TLS handshake timeout"),
	} {
		req := &url.Error{Op: "Get", URL: endpoint, Err: cause}
		require.Same(t, req, WithLookupTimeout(t.Context(), "app", req))
	}
	for _, endpoint := range []string{"http://api.fly.io", "https://api.fly.io:8443", "https://host;whoami"} {
		req := &url.Error{Op: "Get", URL: endpoint, Err: timeout}
		require.Same(t, req, WithLookupTimeout(t.Context(), "app", req))
	}
}

func TestLookupTimeoutThroughProxy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		proxy, err := url.Parse("https://user:password@proxy.example:8443")
		require.NoError(t, err)
		for _, code := range []syscall.Errno{10060, 10061, 0} {
			transport := &http.Transport{
				Proxy:               http.ProxyURL(proxy),
				TLSHandshakeTimeout: time.Second,
				DialContext: func(_ context.Context, network, addr string) (net.Conn, error) {
					if addr != "proxy.example:8443" {
						t.Errorf("unexpected dial to %s", addr)
					}
					if code != 0 {
						return nil, &net.OpError{Op: "dial", Net: network, Err: os.NewSyscallError("connectex", code)}
					}
					client, server := net.Pipe()
					t.Cleanup(func() { server.Close() })

					return client, nil
				},
			}
			client := &http.Client{Transport: transport}
			resp, err := client.Get("https://api.fly.io/api/v1/organizations/example")
			if resp != nil {
				resp.Body.Close()
			}
			require.ErrorContains(t, err, "proxyconnect")
			got := WithLookupTimeout(t.Context(), "organization", err)
			require.ErrorIs(t, got, err)
			hint := flyerr.GetErrorSuggestion(got)
			if code == 10061 {
				require.Empty(t, hint)
				continue
			}
			require.Contains(t, hint, "organization lookup")
			require.Contains(t, hint, "proxy host and port")
			require.NotContains(t, hint, "password")
			require.NotContains(t, hint, "Test-NetConnection api.fly.io")
			if code == 10060 {
				require.Contains(t, hint, "Test-NetConnection")
			} else {
				require.Contains(t, hint, "TLS setup with the HTTPS proxy")
			}
		}
	})
}
