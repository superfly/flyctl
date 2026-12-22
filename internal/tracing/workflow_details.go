package tracing

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"syscall"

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
	var syntax *json.SyntaxError
	var mismatch *json.UnmarshalTypeError
	var untrusted x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	switch {
	case errors.As(err, &syntax):
		return []attribute.KeyValue{attribute.String("error.type", "json_syntax")}
	case errors.As(err, &mismatch):
		return []attribute.KeyValue{attribute.String("error.type", "json_type")}
	case errors.As(err, &untrusted):
		return []attribute.KeyValue{attribute.String("error.type", "tls_unknown_authority")}
	case errors.As(err, &hostname):
		return []attribute.KeyValue{attribute.String("error.type", "tls_hostname")}
	case errors.As(err, &invalid):
		return []attribute.KeyValue{attribute.String("error.type", "tls_certificate_invalid")}
	}
	var postgres interface{ SQLState() string }
	if errors.As(err, &postgres) {
		attrs := []attribute.KeyValue{attribute.String("error.type", "postgresql")}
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
		attrs := []attribute.KeyValue{attribute.String("error.type", "process_exit"), attribute.Int("process.exit.code", exit.ExitCode())}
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

		return []attribute.KeyValue{attribute.String("error.type", "network"), attribute.String("network.error.code", code)}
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

		return []attribute.KeyValue{attribute.String("error.type", "filesystem"), attribute.String("error.os_code", code)}
	}

	if attrs := workflowSSHErrorDetails(err); attrs != nil {
		return attrs
	}
	switch {
	case errors.Is(err, io.ErrUnexpectedEOF):
		return []attribute.KeyValue{attribute.String("error.type", "unexpected_eof")}
	case errors.Is(err, io.EOF):
		return []attribute.KeyValue{attribute.String("error.type", "eof")}
	}

	return nil
}
