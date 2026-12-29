package ssh

import (
	"context"
	"errors"
	"io"
	"net"
	"syscall"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/ssh"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	gossh "golang.org/x/crypto/ssh"
)

// Keep the return site on the command even when child spans are unavailable.
// A started session has already closed its workflow and must stay successful.
func consoleFailure(ctx context.Context, step string, err error) error {
	span := trace.SpanFromContext(ctx)
	if span.IsRecording() {
		span.SetAttributes(attribute.String("ssh.failure.step", step), attribute.String("ssh.failure.kind", consoleFailureKind(err)))
		if step == "connect_ssh" || step == "open_session" {
			span.SetAttributes(attribute.String("ssh.failure.target", consoleTarget(ctx)))
		}
	}

	return err
}

// A joined error does not identify which branch caused the command to fail.
func consoleFailureKind(err error) string {
	for cause := err; cause != nil; cause = errors.Unwrap(cause) {
		if _, ok := cause.(interface{ Unwrap() []error }); ok {
			return "multiple"
		}
	}
	var exit *gossh.ExitError
	var missing *gossh.ExitMissingError
	var dns *net.DNSError
	var nerr *net.OpError
	switch {
	case errors.Is(err, ssh.ErrExecRejected):
		return "exec_rejected"
	case errors.As(err, &missing):
		return "exit_missing"
	case errors.As(err, &exit):
		return "remote_exit"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.As(err, &dns):
		return "dns"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, syscall.ECONNRESET):
		return "reset"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, net.ErrClosed):
		return "closed"
	case errors.As(err, &nerr):
		if nerr.Timeout() {
			return "timeout"
		}
		return "network"
	default:
		return "other"
	}
}

// Mirror lookupAddressAndContainer without exporting an address or hostname.
func consoleTarget(ctx context.Context) string {
	if flag.GetString(ctx, "address") != "" || len(flag.Args(ctx)) > 0 {
		return "explicit"
	}
	return "selected_machine"
}
