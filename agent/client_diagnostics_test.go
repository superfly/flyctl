package agent

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/agent/internal/proto"
	"github.com/superfly/flyctl/internal/tracing"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Ensure each tunnel command negotiates diagnostics, preserves old agent errors, and falls back only when a replaced daemon rejects the new verb.
func TestAgentFailureDiagnostics(t *testing.T) {
	for _, verb := range []string{"establish", "reestablish", "probe"} {
		for _, mode := range []string{"legacy", "diagnostic", "replaced", "structured unsupported"} {
			t.Run(verb+"/"+mode, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				require.NoError(t, err)
				t.Cleanup(func() { _ = listener.Close() })
				requests := make(chan string, 3)
				go func() {
					for range 3 {
						conn, err := listener.Accept()
						if err != nil {
							return
						}
						request, err := proto.Read(conn)
						if err != nil {
							_ = conn.Close()
							return
						}
						requests <- string(request)
						if string(request) == "ping" {
							payload, _ := json.Marshal(map[string]any{"Version": "0.0.0", "ErrorDiagnostics": mode != "legacy"})
							_ = proto.Write(conn, "ok", string(payload))
						} else if mode == "replaced" && strings.Contains(string(request), "-diagnostics") {
							_ = proto.Write(conn, "err", "unsupported command")
						} else if mode == "diagnostic" || mode == "structured unsupported" {
							message := "private original error"
							if mode == "structured unsupported" {
								message = "unsupported command"
							}
							payload, _ := json.Marshal(map[string]any{"message": message, "operation": "tunnel_establish", "reason": "http_handshake", "http_status_code": 403})
							_ = proto.Write(conn, "err", string(payload))
						} else {
							_ = proto.Write(conn, "err", "private original error")
						}
						_ = conn.Close()
					}
				}()
				client := newClient("tcp", listener.Addr().String())
				client.agentRefusedTokens = true
				_, err = client.Ping(ctx)
				require.NoError(t, err)
				switch verb {
				case "establish":
					_, err = client.Establish(ctx, "acme", "blue")
				case "reestablish":
					_, err = client.Reestablish(ctx, "acme", "blue")
				case "probe":
					err = client.Probe(ctx, "acme", "blue")
				}
				message := "private original error"
				if mode == "structured unsupported" {
					message = "unsupported command"
				}
				require.EqualError(t, err, message)
				require.Equal(t, "ping", <-requests)
				want := verb
				if mode != "legacy" {
					want += "-diagnostics"
				}
				require.Equal(t, want+" acme blue", <-requests)
				if mode == "replaced" {
					require.Equal(t, verb+" acme blue", <-requests)
					require.False(t, client.errorDiagnostics.Load())
				}
				if mode == "diagnostic" || mode == "structured unsupported" {
					carrier, ok := err.(interface{ WireGuardFailure() (string, string, int) })
					require.True(t, ok)
					operation, reason, status := carrier.WireGuardFailure()
					require.Equal(t, "tunnel_establish", operation)
					require.Equal(t, "http_handshake", reason)
					require.Equal(t, 403, status)
				}
			})
		}
	}
}

// Ensure agent socket connection and the remote tunnel request have separate
// timings, without exporting the target or flattened agent error response.
func TestSSHDialPhaseDiagnostics(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previous); _ = provider.Shutdown(context.Background()) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx, parent := provider.Tracer("test").Start(ctx, "ssh.dial")
	defer parent.End()
	ctx, _ = tracing.NewSSHAttempt(ctx)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, err = proto.Read(conn)
		if err == nil {
			_ = proto.Write(conn, "err", "private-target-failure")
		}
	}()
	dialer := &dialer{client: newClient("tcp", listener.Addr().String()), slug: "private-org", network: "blue"}
	_, err = dialer.DialContext(ctx, "tcp", "private-host:22")
	require.Error(t, err)
	<-done
	spans := recorder.Ended()
	require.Len(t, spans, 2)
	require.Equal(t, "ssh.agent_connect", spans[0].Name())
	require.Equal(t, codes.Ok, spans[0].Status().Code)
	require.Equal(t, "ssh.tunnel_connect", spans[1].Name())
	require.Equal(t, codes.Error, spans[1].Status().Code)
	require.False(t, spans[1].StartTime().Before(spans[0].EndTime()))
	for _, span := range spans {
		require.Empty(t, span.Events())
		payload, err := json.Marshal(span.Attributes())
		require.NoError(t, err)
		require.NotContains(t, string(payload), "private-")
	}
}
