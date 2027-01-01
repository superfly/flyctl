package imgsrc

import (
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// sentAfterClose is gRPC's error for a write to a stream the client has already
// closed.
const sentAfterClose = "SendMsg called after CloseSend"

const buildkitStartupEOF = `connection error: desc = "transport: authentication handshake failed: EOF"`

type buildkitTransportSpan struct {
	trace.Span
	// readinessProbe is set for the ListWorkers calls that connectDepotSDK
	// retries until a new worker is up.
	readinessProbe bool
	// session is set for Session calls, the only ones flyctl streams to.
	session bool
}

// otelgrpc supplies the status description immediately before the final RPC
// code. Keep the hint on that attempt, never on a potentially recovered build.
func (s buildkitTransportSpan) SetStatus(code codes.Code, description string) {
	if code == codes.Error {
		// flyctl closes the Session stream when it's done with it, and a last
		// write can still follow. That isn't a failure. An error flyctl has
		// already read from the stream ends the span first, so it's still recorded.
		if s.session && description == sentAfterClose {
			return
		}
		if stage, reason := buildkitTransportHint(description); stage != "" {
			s.SetAttributes(attribute.String("buildkit.rpc.transport_stage", stage), attribute.String("buildkit.rpc.transport_reason", reason))
			// A starting worker can close before replying. The "eof" hint
			// also covers unexpected EOF during a partial handshake.
			if s.readinessProbe && description == buildkitStartupEOF {
				return
			}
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
	case strings.HasPrefix(message, "closing transport due to: connection error: desc = \"error reading from server: "):
		var ok bool
		message, _, ok = strings.Cut(message, "\", received prior goaway: ")
		if !ok {
			return "", ""
		}
		stage = "server_read"
	case strings.HasPrefix(message, "error reading from server: "):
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
	case strings.HasSuffix(message, ": EOF"), strings.HasSuffix(message, ": unexpected EOF"):
		reason = "eof"
	case strings.HasSuffix(message, ": connection reset by peer"), strings.HasSuffix(message, "forcibly closed by the remote host."):
		reason = "reset"
	case strings.HasSuffix(message, ": connection refused"), strings.HasSuffix(message, "target machine actively refused it."):
		reason = "refused"
	case strings.HasSuffix(message, "connected host has failed to respond."), strings.HasSuffix(message, "timeout"), strings.HasSuffix(message, "timed out"), strings.HasSuffix(message, "context deadline exceeded"):
		reason = "timeout"
	case stage == "tls_handshake" && strings.Contains(message, "x509: certificate signed by unknown authority"):
		reason = "unknown_authority"
	default:
		reason = "other"
	}

	return stage, reason
}
