package tracing

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"syscall"

	"github.com/Khan/genqlient/graphql"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"go.opentelemetry.io/otel/attribute"
)

// Export typed causes only. Messages, SQL, argv and filesystem paths remain
// private, and a joined error must not borrow one branch's diagnostics.
func workflowErrorDetails(err error) []attribute.KeyValue {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	for current := err; current != nil; {
		if _, joined := current.(interface{ Unwrap() []error }); joined {
			return nil
		}
		wrapped, ok := current.(interface{ Unwrap() error })
		if !ok {
			break
		}
		current = wrapped.Unwrap()
	}
	var attrs []attribute.KeyValue
	if status := workflowHTTPStatus(err); status != 0 {
		attrs = append(attrs, attribute.Int("http.response.status_code", status))
	}
	var postgres interface{ SQLState() string }
	if errors.As(err, &postgres) {
		attrs = append(attrs, attribute.String("error.type", "postgresql"))
		state := postgres.SQLState()
		valid := len(state) == 5
		for _, c := range state {
			valid = valid && (c >= 'A' && c <= 'Z' || c >= '0' && c <= '9')
		}
		if valid {
			attrs = append(attrs, attribute.String("db.response.status_code", state))
		}

		return attrs
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		attrs = append(attrs, attribute.String("error.type", "process_exit"), attribute.Int("process.exit.code", exit.ExitCode()))
		if exit.ProcessState != nil {
			if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				attrs = append(attrs, attribute.Int("process.signal", int(status.Signal())))
			}
		}

		return attrs
	}
	var network *net.OpError
	var dns *net.DNSError
	isNetwork := errors.As(err, &network)
	isDNS := errors.As(err, &dns)
	if isNetwork || isDNS {
		code := "unknown"
		switch {
		case network != nil && network.Timeout() || dns != nil && dns.Timeout():
			code = "timeout"
		case dns != nil && dns.IsNotFound:
			code = "dns_not_found"
		case errors.Is(err, syscall.ECONNREFUSED):
			code = "connection_refused"
		case errors.Is(err, syscall.ECONNRESET):
			code = "connection_reset"
		case errors.Is(err, syscall.EPIPE):
			code = "broken_pipe"
		}

		return append(attrs, attribute.String("error.type", "network"), attribute.String("network.error.code", code))
	}
	var path *os.PathError
	if errors.As(err, &path) {
		code := "unknown"
		for _, item := range []struct {
			err  error
			code string
		}{
			{os.ErrPermission, "permission_denied"}, {os.ErrNotExist, "not_found"},
			{syscall.ENOSPC, "no_space"}, {syscall.EROFS, "read_only"},
			{syscall.EMFILE, "process_file_limit"}, {syscall.ENFILE, "system_file_limit"},
		} {
			if errors.Is(path, item.err) {
				code = item.code
				break
			}
		}

		return append(attrs, attribute.String("error.type", "filesystem"), attribute.String("error.os_code", code))
	}
	if len(attrs) > 0 {
		return append(attrs, attribute.String("error.type", "http"))
	}

	return nil
}

// Use typed response metadata only. Bodies and error messages can contain
// credentials, and an HTTP status alone does not identify who caused a refusal.
func workflowHTTPStatus(err error) int {
	for err != nil {
		var status int
		switch typed := err.(type) {
		case *flaps.FlapsError:
			status = typed.ResponseStatusCode
		case *fly.ApiError:
			status = typed.Status
		case *graphql.HTTPError:
			status = typed.StatusCode
		}
		if status >= 100 && status <= 599 {
			return status
		}
		err = errors.Unwrap(err)
	}

	return 0
}
