package tracing

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
		attrValue(attrs.ToSlice(), "http.client.address_class") != "loopback" || !attrs.HasValue("http.client.ip_family") || !attrs.HasValue("http.client.alpn") || attrs.HasValue("http.client.tls_ms") {
		t.Fatalf("received = %d, attributes = %v", received, attrs)
	}
}

// Ensure a request canceled during a detached dial records the target before the HTTP span ends.
func TestTransportTracePendingDial(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer provider.Shutdown(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	defer close(release)
	base := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		hooks := httptrace.ContextClientTrace(ctx)
		hooks.ConnectStart(network, addr)
		cancel()
		<-release
		hooks.ConnectDone(network, addr, context.Canceled)

		return nil, context.Canceled
	}}
	transport := otelhttp.NewTransport(NewTransport(base), otelhttp.WithTracerProvider(provider))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://198.18.0.1/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := transport.RoundTrip(req)
	if resp != nil {
		resp.Body.Close()
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	attrs := recorder.Ended()[0].Attributes()
	set := attribute.NewSet(attrs...)
	if attrValue(attrs, "http.client.address_class") != "benchmark" || attrValue(attrs, "http.client.ip_family") != "ipv4" || set.HasValue("http.client.connect_ok") {
		t.Fatalf("unexpected pending dial: %v", attrs)
	}
}

// Ensure a failed redial after a stale pooled connection replaces the previous peer and reuse state.
func TestTransportTraceRedial(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/retry" {
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	var dials atomic.Int32
	refused := errors.New("redial refused")
	base := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		if dials.Add(1) == 1 {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		}
		hooks := httptrace.ContextClientTrace(ctx)
		hooks.ConnectStart(network, "198.18.0.1:80")
		hooks.ConnectDone(network, "198.18.0.1:80", refused)

		return nil, refused
	}}
	defer base.CloseIdleConnections()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer provider.Shutdown(t.Context())
	client := http.Client{Transport: otelhttp.NewTransport(NewTransport(base), otelhttp.WithTracerProvider(provider))}
	resp, err := client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	resp, err = client.Get(server.URL + "/retry")
	if resp != nil {
		resp.Body.Close()
	}
	if !errors.Is(err, refused) {
		t.Fatalf("expected failed redial, got %v", err)
	}
	attrs := recorder.Ended()[1].Attributes()
	set := attribute.NewSet(attrs...)
	success, ok := set.Value("http.client.connect_ok")
	reused, _ := set.Value("http.client.connection_reused")
	if !ok || success.AsBool() || reused.AsBool() || !set.HasValue("http.client.connect_ms") || attrValue(attrs, "http.client.address_class") != "benchmark" {
		t.Fatalf("unexpected redial: %v", attrs)
	}
}

// Ensure failed dials expose the peer class and request budget without exporting the target address.
func TestTransportTraceDialTimeout(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer provider.Shutdown(t.Context())
	for _, tc := range []struct{ target, family, class string }{
		{"198.18.0.1:443", "ipv4", "benchmark"},
		{"[::ffff:198.19.255.254]:443", "ipv4", "benchmark"},
		{"198.20.0.1:443", "ipv4", "global_unicast"},
		{"[fd00::1]:443", "ipv6", "private"},
		{"[fe80::1%en0]:443", "ipv6", "link_local"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			recorder.Reset()
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.test/", nil)
			if err != nil {
				t.Fatal(err)
			}
			_, span := provider.Tracer("test").Start(ctx, "HTTP GET")
			hooks := transportTrace(req, span)
			hooks.ConnectStart("tcp", tc.target)
			hooks.ConnectDone("tcp", tc.target, context.DeadlineExceeded)
			span.End()

			attrs := recorder.Ended()[0].Attributes()
			if attrValue(attrs, "http.client.address_class") != tc.class || attrValue(attrs, "http.client.ip_family") != tc.family {
				t.Errorf("target class or family missing: %v", attrs)
			}
			set := attribute.NewSet(attrs...)
			if budget, ok := set.Value("http.client.deadline_remaining_ms"); !ok || budget.AsFloat64() <= 0 || budget.AsFloat64() > 60000 {
				t.Errorf("unexpected budget %v", budget)
			}
			for _, kv := range attrs {
				if strings.Contains(kv.Value.String(), strings.TrimSuffix(tc.target, ":443")) {
					t.Errorf("address leaked in %v", kv)
				}
			}
		})
	}
}
