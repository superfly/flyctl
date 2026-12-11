package imgsrc

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"syscall"

	dockerclient "github.com/docker/docker/client"
	"github.com/moby/buildkit/util/grpcerrors"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
)

type dockerBuildAttemptKey struct{}

// Record the selected Docker backend rather than the set of allowed backends in
// daemon_type. No endpoint, credential, customer input or error text is copied.
func recordDockerBuildBackend(span trace.Span, factory *dockerClientFactory, docker *dockerclient.Client) {
	backend := "local_docker"
	if factory.IsRemote() {
		backend = "unresolved"
		if docker != nil {
			backend = "remote_docker"
		}
		if factory.usedManagedBuilder {
			backend = "managed_docker"
		}
	}
	if !factory.mode.IsAvailable() {
		backend = "unavailable"
	}
	transport := "unresolved"
	if docker != nil {
		transport = dockerBuildTransport(docker.DaemonHost())
		if factory.usedWireguard {
			transport = "wireguard"
		}
	}
	span.SetAttributes(attribute.String("builder.backend", backend), attribute.String("builder.transport", transport))
}

func dockerBuildTransport(host string) string {
	endpoint, err := url.Parse(host)
	if err != nil {
		return "unknown"
	}
	switch endpoint.Scheme {
	case "tcp", "http", "https", "unix", "npipe":
		return endpoint.Scheme
	default:
		return "unknown"
	}
}

// Each Dockerfile attempt closes with its own returned outcome. Failed gRPC
// connection attempts remain children and cannot label a later successful build.
func recordDockerBuildResult(ctx context.Context, span trace.Span, phase string, err error, skipped bool) {
	outcome := "success"
	if skipped {
		outcome = "skipped"
	}
	if err != nil {
		outcome = "error"
	}
	contextStatus := "active"
	switch ctx.Err() {
	case context.Canceled:
		contextStatus = "canceled"
	case context.DeadlineExceeded:
		contextStatus = "deadline_exceeded"
	}
	attrs := []attribute.KeyValue{
		attribute.String("builder.phase", phase),
		attribute.String("builder.outcome", outcome),
		attribute.String("builder.context.status", contextStatus),
	}
	if attempt, ok := ctx.Value(dockerBuildAttemptKey{}).(trace.SpanContext); ok && attempt.IsValid() {
		attrs = append(attrs, attribute.String("builder.attempt.id", attempt.SpanID().String()))
	}
	if err != nil {
		code, httpStatus := dockerBuildErrorCode(err)
		attrs = append(attrs, attribute.String("builder.error.code", code))
		if httpStatus != 0 {
			attrs = append(attrs, attribute.Int("builder.upgrade.http_status_code", httpStatus))
		}
	}
	span.SetAttributes(attrs...)
}

func dockerBuildErrorCode(err error) (string, int) {
	// Do not borrow one failure from a mixed joined error.
	for current := err; current != nil; {
		if _, joined := current.(interface{ Unwrap() []error }); joined {
			return "unknown", 0
		}
		wrapped, ok := current.(interface{ Unwrap() error })
		if !ok {
			// Moby's upgrade refusal is untyped. Accept only its complete fixed
			// format, including through the existing recovery-advice wrapper.
			if value, found := strings.CutPrefix(current.Error(), "unable to upgrade to h2c, received "); found && len(value) == 3 {
				if status, parseErr := strconv.Atoi(value); parseErr == nil && status >= 100 && status <= 599 {
					return "http_upgrade_refused", status
				}
			}

			break
		}
		current = wrapped.Unwrap()
	}
	switch {
	case errors.Is(err, context.Canceled):
		return "context_canceled", 0
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded", 0
	case errors.Is(err, io.EOF):
		return "connection_eof", 0
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "unexpected_eof", 0
	case errors.Is(err, syscall.EADDRNOTAVAIL):
		return "local_address_unavailable", 0
	case errors.Is(err, syscall.ECONNRESET):
		return "connection_reset", 0
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection_refused", 0
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
		return "network_unreachable", 0
	case errors.Is(err, syscall.ENOSPC):
		return "no_space", 0
	}
	var unknownAuthority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var record tls.RecordHeaderError
	var network net.Error
	switch {
	case errors.As(err, &unknownAuthority):
		return "tls_unknown_authority", 0
	case errors.As(err, &hostname):
		return "tls_hostname_mismatch", 0
	case errors.As(err, &record):
		return "tls_record_invalid", 0
	case errors.As(err, &network) && network.Timeout():
		return "network_timeout", 0
	case IsBuildFailure(err):
		return "build_command_exit", 0
	}
	if status, ok := grpcerrors.AsGRPCStatus(err); ok {
		// Match only the pinned transport's fixed markers; never emit its
		// message, which can include addresses, paths or customer output.
		switch status.Code() {
		case codes.Canceled:
			if status.Message() == "grpc: the client connection is closing" || strings.HasSuffix(status.Message(), ": grpc: the client connection is closing") {
				return "connection_closing", 0
			}
			return "rpc_canceled", 0
		case codes.Unavailable:
			return dockerBuildUnavailableCode(status.Message()), 0
		case codes.DeadlineExceeded:
			return "rpc_deadline_exceeded", 0
		case codes.Unauthenticated:
			return "rpc_unauthenticated", 0
		case codes.PermissionDenied:
			return "rpc_permission_denied", 0
		case codes.ResourceExhausted:
			return "rpc_resource_exhausted", 0
		case codes.NotFound:
			return "rpc_not_found", 0
		case codes.Internal:
			return "rpc_internal", 0
		case codes.DataLoss:
			return "rpc_data_loss", 0
		}
	}

	return "unknown", 0
}

// gRPC flattens network causes to text. Recognize only fixed markers from its
// pinned transport; addresses and arbitrary trailing text are never exported.
func dockerBuildUnavailableCode(message string) string {
	if message == "error reading from server: EOF" {
		return "connection_eof"
	}
	if strings.HasPrefix(message, "error reading from server: read tcp ") {
		for suffix, code := range map[string]string{
			": read: operation timed out":                                               "network_timeout",
			": read: connection timed out":                                              "network_timeout",
			": read: connection reset by peer":                                          "connection_reset",
			": read: can't assign requested address":                                    "local_address_unavailable",
			": read: cannot assign requested address":                                   "local_address_unavailable",
			": read: no route to host":                                                  "network_unreachable",
			": wsarecv: An existing connection was forcibly closed by the remote host.": "connection_reset",
			": wsarecv: A connection attempt failed because the connected party did not properly respond after a period of time, or established connection failed because connected host has failed to respond.": "network_timeout",
		} {
			if strings.HasSuffix(message, suffix) {
				return code
			}
		}
	}
	if strings.HasPrefix(message, "connection error: desc = \"transport: authentication handshake failed: ") {
		switch {
		case strings.HasSuffix(message, "x509: certificate signed by unknown authority\""):
			return "tls_unknown_authority"
		case strings.HasSuffix(message, "tls: first record does not look like a TLS handshake\""):
			return "tls_record_invalid"
		case strings.HasSuffix(message, "handshake failed: EOF\""):
			return "tls_handshake_eof"
		}
	}

	return "rpc_unavailable"
}
