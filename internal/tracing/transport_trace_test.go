package tracing

import (
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"testing"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Ensure a TLS EOF is distinguishable from an EOF after sending the request.
func TestTransportTraceEOF(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer provider.Shutdown(t.Context())

	// Model a successful TCP connection followed by a failed handshake.
	inner := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		hooks := httptrace.ContextClientTrace(req.Context())
		hooks.DNSStart(httptrace.DNSStartInfo{Host: "example.test"})
		hooks.DNSDone(httptrace.DNSDoneInfo{})
		hooks.ConnectStart("tcp", "[::1]:443")
		hooks.ConnectStart("tcp", "127.0.0.1:443")
		hooks.ConnectDone("tcp", "127.0.0.1:443", nil)
		hooks.ConnectDone("tcp", "[::1]:443", io.EOF)
		hooks.TLSHandshakeStart()
		hooks.TLSHandshakeDone(tls.ConnectionState{}, io.EOF)

		return nil, io.EOF
	})
	// Abort a real HTTPS request before returning any response headers.
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	defer server.Close()

	for _, tc := range []struct {
		name string
		url  string
		base http.RoundTripper
		sent bool
	}{
		{"during TLS", "https://example.test/", inner, false},
		{"after write", server.URL, server.Client().Transport, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder.Reset()
			transport := otelhttp.NewTransport(NewTransport(tc.base), otelhttp.WithTracerProvider(provider))
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tc.url, nil)
			if err != nil {
				t.Fatal(err)
			}
			if resp, err := transport.RoundTrip(req); !errors.Is(err, io.EOF) {
				if resp != nil {
					resp.Body.Close()
				}
				t.Fatalf("expected EOF, got %v", err)
			}
			attrs := attribute.NewSet(recorder.Ended()[0].Attributes()...)
			for key, want := range map[attribute.Key]bool{
				"http.client.connect_ok": true,
				"http.client.tls_ok":     tc.sent,
			} {
				if v, ok := attrs.Value(key); !ok || v.AsBool() != want {
					t.Fatalf("%s = %v, want %v", key, v, want)
				}
			}
			if family, ok := attrs.Value("http.client.ip_family"); !ok || (!tc.sent && family.AsString() != "ipv4") {
				t.Fatalf("unexpected address family: %v", family)
			}
			if attrs.HasValue("http.client.first_response_byte_ms") || !attrs.HasValue("http.client.tls_ms") {
				t.Fatalf("unexpected EOF timing: %v", attrs)
			}
			if v, ok := attrs.Value("http.client.write_ok"); ok != tc.sent || v.AsBool() != tc.sent {
				t.Fatalf("write result = %v, present = %v", v, ok)
			}
		})
	}
}

// Ensure a reused connection reports its protocol and address family and preserves caller hooks.
func TestTransportTraceReuse(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer provider.Shutdown(t.Context())
	transport := otelhttp.NewTransport(NewTransport(server.Client().Transport), otelhttp.WithTracerProvider(provider))
	var received int
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{GotFirstResponseByte: func() { received++ }})
	for range 2 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := transport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	attrs := attribute.NewSet(recorder.Ended()[1].Attributes()...)
	reused, _ := attrs.Value("http.client.connection_reused")
	if received != 2 || !reused.AsBool() || !attrs.HasValue("http.client.first_response_byte_ms") ||
		!attrs.HasValue("http.client.ip_family") || !attrs.HasValue("http.client.alpn") || attrs.HasValue("http.client.tls_ms") {
		t.Fatalf("received = %d, attributes = %v", received, attrs)
	}
}
