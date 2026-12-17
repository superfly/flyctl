package tracing

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"runtime"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func recordDials(t *testing.T, run func(*httptrace.ClientTrace, func())) sdktrace.ReadOnlySpan {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer provider.Shutdown(t.Context())
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.test/", nil)
	require.NoError(t, err)
	_, span := provider.Tracer("test").Start(req.Context(), "HTTP GET")
	run(transportTrace(req, span))
	span.End()

	return recorder.Ended()[0]
}

// Ensure racing dials remain in start order across a retry without changing the final connection summary.
func TestTransportTraceDialRace(t *testing.T) {
	span := recordDials(t, func(h *httptrace.ClientTrace, finish func()) {
		h.GetConn("example.test:443")
		h.ConnectStart("tcp", "[fd00::1]:443")
		h.ConnectStart("tcp", "198.18.0.1:443")
		h.ConnectDone("tcp", "198.18.0.1:443", nil)
		conn, peer := net.Pipe()
		defer conn.Close()
		defer peer.Close()
		h.GotConn(httptrace.GotConnInfo{Conn: conn})
		h.GetConn("example.test:443")
		h.ConnectDone("tcp", "[fd00::1]:443", context.Canceled)
		h.ConnectStart("tcp4", "127.0.0.1:443")
		h.ConnectDone("tcp4", "127.0.0.1:443", fmt.Errorf("sensitive: %w", context.DeadlineExceeded))
		finish()
	})
	require.Equal(t, "loopback", attrValue(span.Attributes(), "http.client.address_class"))
	events := span.Events()
	require.Len(t, events, 3)
	for i, result := range []string{"canceled", "ok", "deadline"} {
		e := events[i]
		require.Equal(t, "http.client.connect", e.Name)
		require.Contains(t, e.Attributes, attribute.Int("http.client.connect_attempt", i+1))
		require.Contains(t, e.Attributes, attribute.Int64("http.client.connect_start_unix_ms", e.Time.UnixMilli()))
		require.Equal(t, result, attrValue(e.Attributes, "http.client.connect_result"))
		require.Equal(t, []string{"ipv6", "ipv4", "ipv4"}[i], attrValue(e.Attributes, "http.client.ip_family"))
		require.Equal(t, []string{"private", "benchmark", "loopback"}[i], attrValue(e.Attributes, "http.client.address_class"))
		attrs := attribute.NewSet(e.Attributes...)
		elapsed, ok := attrs.Value("http.client.connect_elapsed_ms")
		require.True(t, ok && elapsed.AsFloat64() >= 0)
	}
	for _, private := range []string{"fd00::1", "198.18.0.1", "127.0.0.1", "example.test", "sensitive"} {
		require.NotContains(t, fmt.Sprint(events), private)
	}
}

// Ensure same-target overlap, detached completions and excess dials cannot invent results or flood a span.
func TestTransportTraceDialOverlap(t *testing.T) {
	span := recordDials(t, func(h *httptrace.ClientTrace, finish func()) {
		const target = "private.test:443"
		h.ConnectStart("tcp", target)
		h.ConnectStart("tcp", target)
		h.ConnectDone("tcp", target, nil)
		h.ConnectDone("tcp", target, context.Canceled)
		h.ConnectStart("tcp6", "[::1]:443")
		for range maxTCPDialEvents {
			h.ConnectStart("tcp", target)
			h.ConnectDone("tcp", target, os.ErrDeadlineExceeded)
		}
		finish()
		h.ConnectDone("tcp6", "[::1]:443", nil)
	})
	events := span.Events()
	require.Len(t, events, maxTCPDialEvents)
	require.Contains(t, span.Attributes(), attribute.Int("http.client.connect_events_dropped", 3))
	require.NotContains(t, fmt.Sprint(events), "private.test")
	for _, e := range events[:2] {
		require.Equal(t, "overlap", attrValue(e.Attributes, "http.client.connect_result"))
		attrs := attribute.NewSet(e.Attributes...)
		require.False(t, attrs.HasValue("http.client.connect_elapsed_ms"))
	}
	require.Equal(t, "pending", attrValue(events[2].Attributes, "http.client.connect_result"))
	require.Equal(t, "deadline", attrValue(events[3].Attributes, "http.client.connect_result"))
}

// Ensure only allowlisted native Winsock failures carry a code, even under the net and syscall wrappers.
func TestTransportTraceConnectEx(t *testing.T) {
	span := recordDials(t, func(h *httptrace.ClientTrace, finish func()) {
		for _, code := range []syscall.Errno{10060, 10061, 12345} {
			h.ConnectStart("tcp", "127.0.0.1:443")
			h.ConnectDone("tcp", "127.0.0.1:443", &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connectex", code)})
		}
		finish()
	})
	events := span.Events()
	require.Len(t, events, 3)
	for i, e := range events {
		attrs := attribute.NewSet(e.Attributes...)
		if runtime.GOOS != "windows" || i == 2 {
			require.False(t, attrs.HasValue("http.client.winsock_error"))
			continue
		}
		require.Contains(t, e.Attributes, attribute.Int("http.client.winsock_error", 10060+i))
		require.Equal(t, []string{"timeout", "error"}[i], attrValue(e.Attributes, "http.client.connect_result"))
	}
}
