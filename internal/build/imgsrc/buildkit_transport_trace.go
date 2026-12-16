package imgsrc

import (
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"strings"
)

type buildkitTransportSpan struct{ trace.Span }

// otelgrpc supplies the status description immediately before the final RPC
// code. Keep the hint on that attempt, never on a potentially recovered build.
func (s buildkitTransportSpan) SetStatus(code codes.Code, description string) {
	if code == codes.Error {
		if stage, reason := buildkitTransportHint(description); stage != "" {
			s.Span.SetAttributes(attribute.String("buildkit.rpc.transport_stage", stage), attribute.String("buildkit.rpc.transport_reason", reason))
		}
	}
	s.Span.SetStatus(code, description)
}

// Recognize only gRPC transport envelopes. Build output can contain arbitrary
// text including nested connection errors from a Dockerfile command.
func buildkitTransportHint(message string) (stage, reason string) {
	switch {
	case message == "grpc: the client connection is closing":
		return "client_close", "closed"
	case isDepotStatusConnectionLoss(message):
		stage = "server_read"
	case strings.HasPrefix(message, "connection error: desc = \"") && strings.HasSuffix(message, "\""):
		message = strings.TrimSuffix(strings.TrimPrefix(message, "connection error: desc = \""), "\"")
		switch {
		case strings.HasPrefix(message, "transport: Error while dialing: "):
			stage = "dial"
		case strings.HasPrefix(message, "transport: authentication handshake failed: "):
			stage = "tls_handshake"
		case strings.HasPrefix(message, "error reading server preface: "):
			stage = "server_preface"
		default:
			return "", ""
		}
	default:
		return "", ""
	}
	switch {
	case strings.HasSuffix(message, ": EOF"):
		reason = "eof"
	case strings.HasSuffix(message, ": connection reset by peer"), strings.HasSuffix(message, "forcibly closed by the remote host."):
		reason = "reset"
	case strings.HasSuffix(message, ": connection refused"):
		reason = "refused"
	case strings.HasSuffix(message, "timeout"), strings.HasSuffix(message, "timed out"), strings.HasSuffix(message, "context deadline exceeded"):
		reason = "timeout"
	case strings.HasSuffix(message, "x509: certificate signed by unknown authority"):
		reason = "unknown_authority"
	default:
		reason = "other"
	}
	return stage, reason
}
