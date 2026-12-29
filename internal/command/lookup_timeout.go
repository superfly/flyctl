package command

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"syscall"

	"github.com/superfly/flyctl/internal/flyerr"
)

// Only put simple hostnames in a copyable PowerShell command.
var lookupHost = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]*$`)

// WithLookupTimeout adds advice to the final GET error, after client retries.
func WithLookupTimeout(ctx context.Context, lookup string, err error) error {
	var req *url.Error
	if ctx.Err() != nil || !errors.As(err, &req) || req.Op != "Get" || flyerr.GetErrorSuggestion(err) != "" {
		return err
	}
	u, parseErr := url.Parse(req.URL)
	if parseErr != nil || u.Scheme != "https" || (u.Port() != "" && u.Port() != "443") || !lookupHost.MatchString(u.Hostname()) {
		return err
	}

	// net/http wraps failures reaching the proxy, before the tunnel is
	// established. The request URL still names the API, not the proxy.
	cause := req.Err
	proxy, ok := cause.(*net.OpError)
	viaProxy := ok && proxy.Op == "proxyconnect"
	if viaProxy {
		cause = proxy.Err
	}

	// net/http's handshake timeout type is unexported. A timeout alone
	// could be a caller deadline or a timeout waiting for response headers.
	if e, ok := cause.(net.Error); ok && e.Timeout() && e.Error() == "net/http: TLS handshake timeout" {
		if viaProxy {
			return flyerr.WithSuggestion(err, fmt.Sprintf("TLS setup with the HTTPS proxy timed out during the %s lookup on %s. Check the proxy host and port from the same environment.", lookup, u.Hostname()))
		}

		return flyerr.WithSuggestion(err, fmt.Sprintf("TLS setup timed out during the %s lookup. Check HTTPS connectivity to %s from the same environment and review any configured HTTPS proxy.", lookup, u.Hostname()))
	}

	// ConnectEx reports WSAETIMEDOUT, which doesn't match Go's ETIMEDOUT.
	op, ok := cause.(*net.OpError)
	if !ok || op.Op != "dial" || (op.Net != "tcp" && op.Net != "tcp4" && op.Net != "tcp6") {
		return err
	}
	call, ok := op.Err.(*os.SyscallError)
	if !ok || call.Syscall != "connectex" || call.Err != syscall.Errno(10060) {
		return err
	}

	if viaProxy {
		return flyerr.WithSuggestion(err, fmt.Sprintf("The TCP connection to the proxy timed out during the %s lookup on %s. In PowerShell, test the configured proxy host and port with `Test-NetConnection`.", lookup, u.Hostname()))
	}

	return flyerr.WithSuggestion(err, fmt.Sprintf("The TCP connection timed out during the %s lookup. In PowerShell, run `Test-NetConnection %s -Port 443`.", lookup, u.Hostname()))
}
