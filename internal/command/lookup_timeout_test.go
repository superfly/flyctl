package command

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"syscall"
	"testing"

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
