package agent

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Ensure only a terminal probe failure reports the retry history without the org or DNS addresses.
func TestTunnelProbeTrace(t *testing.T) {
	for _, reply := range []string{timedOutDNSProbe, ""} {
		recorder := tracetest.NewSpanRecorder()
		provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
		ctx, span := provider.Tracer("test").Start(t.Context(), "wait")
		client, _ := probeClient(t, timedOutProbe, reply)
		err := client.WaitForTunnel(ctx, "acme", "")
		span.End()
		attrs := map[string]any{}
		for _, a := range recorder.Ended()[0].Attributes() {
			attrs[string(a.Key)] = a.Value.AsInterface()
		}
		if reply == "" {
			require.NoError(t, err)
			require.Empty(t, attrs)
			continue
		}
		require.ErrorContains(t, err, "i/o timeout")
		require.Equal(t, map[string]any{"wireguard.probe.attempts": int64(2), "wireguard.probe.retried_timeout": true, "wireguard.probe.result": "dns_read_timeout", "wireguard.probe.wait_context": "active"}, attrs)
	}
}

// Ensure a locally exhausted wait is distinguishable from a caller deadline.
func TestTunnelWaitDeadlineSource(t *testing.T) {
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	require.Equal(t, "wait_deadline", tunnelWaitContext(t.Context(), ctx))
	require.Equal(t, "caller_deadline", tunnelWaitContext(ctx, ctx))
}

// Ensure a pre-canceled wait does not count the context error as an agent reply.
func TestCanceledTunnelProbeTrace(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	ctx, span := provider.Tracer("test").Start(t.Context(), "wait")
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	client, _ := probeClient(t)
	require.Error(t, client.WaitForTunnel(ctx, "acme", ""))
	span.End()
	attrs := map[string]any{}
	for _, a := range recorder.Ended()[0].Attributes() {
		attrs[string(a.Key)] = a.Value.AsInterface()
	}
	require.Equal(t, map[string]any{"wireguard.probe.attempts": int64(0), "wireguard.probe.retried_timeout": false, "wireguard.probe.result": "not_attempted", "wireguard.probe.wait_context": "caller_canceled"}, attrs)
}
