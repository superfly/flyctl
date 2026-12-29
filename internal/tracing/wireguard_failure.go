package tracing

import (
	"errors"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type wireGuardFailure interface{ WireGuardFailure() (string, string, int) }

// Inspect only a single cause chain. A joined error cannot attribute another
// branch's transport failure to this workflow's terminal result.
func recordWireGuardFailure(span trace.Span, err error) {
	for err != nil {
		if detail, ok := err.(wireGuardFailure); ok {
			operation, reason, status := detail.WireGuardFailure()
			switch operation {
			case "organization_lookup", "tunnel_establish", "tunnel_probe":
			default:
				return
			}
			switch reason {
			case "unauthorized", "invalid_request", "transient", "no_token", "malformed_reply", "no_hello", "tls", "dial", "rebuild", "other", "canceled", "deadline", "http_handshake":
			default:
				return
			}
			span.SetAttributes(attribute.String("wireguard.failure.operation", operation), attribute.String("wireguard.failure.reason", reason))
			if reason == "http_handshake" && status >= 100 && status <= 599 {
				span.SetAttributes(attribute.Int("wireguard.failure.http_status_code", status))
			}

			return
		}
		err = errors.Unwrap(err)
	}
}
