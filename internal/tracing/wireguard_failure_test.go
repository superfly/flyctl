package tracing

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

type diagnosticWireGuardFailure struct {
	operation, reason string
	status            int
}

func (e *diagnosticWireGuardFailure) Error() string { return "private token and server reply" }
func (e *diagnosticWireGuardFailure) WireGuardFailure() (string, string, int) {
	return e.operation, e.reason, e.status
}

// Ensure terminal workflows preserve allowlisted IPC causes through wrappers and never borrow from joins or leak text.
func TestWorkflowWireGuardFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"wrapped", fmt.Errorf("private wrapper: %w", &diagnosticWireGuardFailure{"tunnel_establish", "http_handshake", 403}), true},
		{"joined", errors.Join(errors.New("other"), &diagnosticWireGuardFailure{"tunnel_establish", "http_handshake", 403}), false},
		{"untrusted reason", &diagnosticWireGuardFailure{"tunnel_establish", "private-token", 403}, false},
		{"untrusted operation", &diagnosticWireGuardFailure{"private-hostname", "http_handshake", 403}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := sdktrace.NewTracerProvider()
			t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
			ctx, span := provider.Tracer("test").Start(t.Context(), "workflow.prepare_connection")
			finishWorkflowSpan(ctx, span, tc.err)
			attrs := span.(sdktrace.ReadOnlySpan).Attributes()
			if tc.want {
				require.Contains(t, attrs, attribute.String("wireguard.failure.operation", "tunnel_establish"))
				require.Contains(t, attrs, attribute.String("wireguard.failure.reason", "http_handshake"))
				require.Contains(t, attrs, attribute.Int("wireguard.failure.http_status_code", 403))
			} else {
				for _, attr := range attrs {
					require.NotContains(t, string(attr.Key), "wireguard.failure.")
				}
			}
			require.NotContains(t, fmt.Sprint(attrs), "private")
		})
	}
}
