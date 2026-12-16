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
			if v, ok := attrs.Value("http.client.request_serialized"); ok != tc.sent || v.AsBool() != tc.sent {
				t.Fatalf("serialization result = %v, present = %v", v, ok)
			}
		})
	}
}

// Ensure a reused connection reports its protocol and address family and preserves caller hooks.
func TestTransportTraceReuse(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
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
	first := attribute.NewSet(recorder.Ended()[0].Attributes()...)
	if !first.HasValue("http.client.tls_ms") || !first.HasValue("http.client.connect_ms") {
		t.Fatalf("missing initial HTTP/2 timings: %v", first)
	}
	attrs := attribute.NewSet(recorder.Ended()[1].Attributes()...)
	reused, _ := attrs.Value("http.client.connection_reused")
	protocol, _ := attrs.Value("http.client.alpn")
	if received != 2 || !reused.AsBool() || !attrs.HasValue("http.client.first_response_byte_ms") ||
		attrValue(attrs.ToSlice(), "http.client.address_class") != "loopback" || !attrs.HasValue("http.client.ip_family") ||
		protocol.AsString() != "h2" || attrs.HasValue("http.client.tls_ms") {
		t.Fatalf("received = %d, attributes = %v", received, attrs)
	}
}

// Ensure a TLS failure on net/http's internal retry has no stale fields from the reused connection.
func TestTransportTraceRetry(t *testing.T) {
	attrs := traceFailedRequest(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		hooks := httptrace.ContextClientTrace(req.Context())
		conn, peer := net.Pipe()
		defer conn.Close()
		defer peer.Close()

		hooks.GetConn("example.test:443")
		hooks.GotConn(httptrace.GotConnInfo{Conn: conn, Reused: true, WasIdle: true})
		hooks.WroteRequest(httptrace.WroteRequestInfo{})
		// The peer closes the idle connection and net/http retries the GET.
		hooks.GetConn("example.test:443")
		hooks.ConnectStart("tcp", "127.0.0.1:443")
		hooks.ConnectDone("tcp", "127.0.0.1:443", nil)
		hooks.TLSHandshakeStart()
		hooks.TLSHandshakeDone(tls.ConnectionState{}, io.EOF)

		return nil, io.EOF
	}), io.EOF)
	count, _ := attrs.Value("http.client.get_conn_count")
	ok, present := attrs.Value("http.client.tls_ok")
	if count.AsInt64() != 2 || !present || ok.AsBool() || attrs.HasValue("http.client.connection_reused") ||
		attrs.HasValue("http.client.request_serialized") || attrs.HasValue("http.client.serialization_ms") {
		t.Fatalf("unexpected retry attributes: %v", attrs)
	}
}

// Ensure an idle HTTP/2 pool miss doesn't hide a TLS EOF on the only dial.
func TestTransportTraceStaleHTTP2(t *testing.T) {
	attrs := traceFailedRequest(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		hooks := httptrace.ContextClientTrace(req.Context())
		// A stale HTTP/2 entry returns ErrNoCachedConn before any dial or GotConn.
		hooks.GetConn("example.test:443")
		hooks.GetConn("example.test:443")
		hooks.ConnectStart("tcp", "127.0.0.1:443")
		hooks.ConnectDone("tcp", "127.0.0.1:443", nil)
		hooks.TLSHandshakeStart()
		hooks.TLSHandshakeDone(tls.ConnectionState{}, io.EOF)

		return nil, io.EOF
	}), io.EOF)
	count, _ := attrs.Value("http.client.get_conn_count")
	ok, present := attrs.Value("http.client.tls_ok")
	if count.AsInt64() != 2 || !present || ok.AsBool() || !attrs.HasValue("http.client.connect_ms") {
		t.Fatalf("missing reconnect fields: %v", attrs)
	}
}

// Ensure an unused dial cannot report a TLS error on a pooled connection or its retry.
func TestTransportTraceBackgroundDial(t *testing.T) {
	for _, retry := range []bool{false, true} {
		attrs := traceFailedRequest(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			hooks := httptrace.ContextClientTrace(req.Context())
			conn, peer := net.Pipe()
			defer conn.Close()
			defer peer.Close()

			hooks.GetConn("example.test:443")
			hooks.ConnectStart("tcp", "127.0.0.1:443")
			hooks.ConnectDone("tcp", "127.0.0.1:443", nil)
			hooks.TLSHandshakeStart()
			hooks.GotConn(httptrace.GotConnInfo{Conn: conn, Reused: true})
			hooks.WroteRequest(httptrace.WroteRequestInfo{})
			if retry {
				hooks.GetConn("example.test:443")
				hooks.TLSHandshakeStart()
			}
			// The background handshake fails after the pooled connection won.
			hooks.TLSHandshakeDone(tls.ConnectionState{}, io.EOF)

			return nil, io.EOF
		}), io.EOF)
		reused, _ := attrs.Value("http.client.connection_reused")
		if reused.AsBool() == retry || attrs.HasValue("http.client.tls_ok") || attrs.HasValue("http.client.connect_ok") ||
			attrs.HasValue("http.client.ip_family") || attrs.HasValue("http.client.address_class") {
			t.Fatalf("unexpected background dial attributes (retry=%t): %v", retry, attrs)
		}
	}
}

// Ensure a dial still in DNS when a pooled connection wins cannot poison the next handshake.
func TestTransportTraceRetryDuringDNS(t *testing.T) {
	attrs := traceFailedRequest(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		hooks := httptrace.ContextClientTrace(req.Context())
		conn, peer := net.Pipe()
		defer conn.Close()
		defer peer.Close()

		hooks.GetConn("example.test:443")
		hooks.DNSStart(httptrace.DNSStartInfo{Host: "example.test"})
		// net/http hands a connection directly to a waiting request.
		hooks.GotConn(httptrace.GotConnInfo{Conn: conn, Reused: true, WasIdle: false})
		hooks.WroteRequest(httptrace.WroteRequestInfo{})
		hooks.GetConn("example.test:443")
		hooks.DNSDone(httptrace.DNSDoneInfo{})
		hooks.ConnectStart("tcp", "127.0.0.1:443")
		hooks.ConnectDone("tcp", "127.0.0.1:443", nil)
		hooks.TLSHandshakeStart()
		hooks.TLSHandshakeStart()
		hooks.TLSHandshakeDone(tls.ConnectionState{}, io.EOF)
		hooks.TLSHandshakeDone(tls.ConnectionState{NegotiatedProtocol: "h2"}, nil)
		hooks.GotConn(httptrace.GotConnInfo{Conn: conn})
		hooks.WroteRequest(httptrace.WroteRequestInfo{})

		return nil, io.EOF
	}), io.EOF)
	serialized, _ := attrs.Value("http.client.request_serialized")
	if !serialized.AsBool() || attrs.HasValue("http.client.tls_ok") || attrs.HasValue("http.client.connect_ms") {
		t.Fatalf("ambiguous dial reported on retry: %v", attrs)
	}
}

// Ensure the first use of another request's HTTP/2 connection can't inherit dial or retry fields.
func TestTransportTraceHTTP2Handoff(t *testing.T) {
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	dial := func() *tls.Conn {
		t.Helper()
		config := server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
		config.NextProtos = []string{"h2"}
		conn, err := tls.Dial("tcp", server.Listener.Addr().String(), config)
		if err != nil {
			t.Fatal(err)
		}

		return conn
	}
	own := dial()
	defer own.Close()
	other := dial()
	defer other.Close()

	for _, retry := range []bool{false, true} {
		attrs := traceFailedRequest(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			hooks := httptrace.ContextClientTrace(req.Context())
			hooks.GetConn("example.test:443")
			hooks.TLSHandshakeStart()
			hooks.TLSHandshakeDone(own.ConnectionState(), nil)
			if retry {
				hooks.GotConn(httptrace.GotConnInfo{Conn: own})
				hooks.WroteRequest(httptrace.WroteRequestInfo{})
			}
			// The HTTP/2 pool skips GetConn for a connection supplied by net/http.
			hooks.GotConn(httptrace.GotConnInfo{Conn: other})

			return nil, io.EOF
		}), io.EOF)
		if attrs.HasValue("http.client.request_serialized") || attrs.HasValue("http.client.tls_ms") {
			t.Errorf("unexpected HTTP/2 handoff fields (retry=%t): %v", retry, attrs)
		}
	}
}

// Ensure a canceled HTTPS tunnel doesn't report the proxy's handshake as the origin's.
func TestTransportTraceProxyTLS(t *testing.T) {
	for _, originStarted := range []bool{false, true} {
		attrs := traceFailedRequest(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			hooks := httptrace.ContextClientTrace(req.Context())
			hooks.GetConn("proxy.test:443")
			hooks.TLSHandshakeStart()
			hooks.TLSHandshakeDone(tls.ConnectionState{}, nil)
			// Cancellation can occur during CONNECT or after it succeeds.
			if originStarted {
				hooks.TLSHandshakeStart()
			}

			return nil, context.Canceled
		}), context.Canceled)
		if attrs.HasValue("http.client.tls_ok") || attrs.HasValue("http.client.tls_ms") {
			t.Fatalf("proxy TLS reported (origin started=%t): %v", originStarted, attrs)
		}
	}
}

type failedFlushConn struct{ net.Conn }

func (failedFlushConn) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// Ensure a small HTTP/1 GET serialized before a failed flush makes no claim about socket writes.
func TestTransportTraceFailedFlush(t *testing.T) {
	conn, peer := net.Pipe()
	defer peer.Close()
	transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return failedFlushConn{conn}, nil
	}}
	defer transport.CloseIdleConnections()
	attrs := traceFailedRequest(t, transport, io.ErrClosedPipe)
	serialized, _ := attrs.Value("http.client.request_serialized")
	if !serialized.AsBool() || attrs.HasValue("http.client.write_ok") || attrs.HasValue("http.client.first_response_byte_ms") {
		t.Fatalf("unexpected failed flush attributes: %v", attrs)
	}
}

func traceFailedRequest(t *testing.T, inner http.RoundTripper, want error) attribute.Set {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer provider.Shutdown(t.Context())
	transport := otelhttp.NewTransport(NewTransport(inner), otelhttp.WithTracerProvider(provider))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.test/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := transport.RoundTrip(req)
	if resp != nil {
		resp.Body.Close()
	}
	if !errors.Is(err, want) {
		t.Fatalf("expected %v, got %v", want, err)
	}

	return attribute.NewSet(recorder.Ended()[0].Attributes()...)
}

// Ensure cancellation reports only the pending target after a parallel or sequential dial fails.
func TestTransportTracePendingDial(t *testing.T) {
	for _, order := range []string{"parallel", "sequential"} {
		t.Run(order, func(t *testing.T) {
			release := make(chan struct{})
			defer close(release)
			attrs := traceFailedRequest(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				ctx, cancel := context.WithCancel(req.Context())
				defer cancel()
				base := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					hooks := httptrace.ContextClientTrace(ctx)
					if order == "parallel" {
						hooks.ConnectStart(network, "198.18.0.1:80")
					}
					hooks.ConnectStart(network, "[::1]:80")
					hooks.ConnectDone(network, "[::1]:80", io.EOF)
					if order == "sequential" {
						hooks.ConnectStart(network, "198.18.0.1:80")
					}
					cancel()
					<-release
					hooks.ConnectDone(network, "198.18.0.1:80", context.Canceled)

					return nil, context.Canceled
				}}

				return base.RoundTrip(req.WithContext(ctx))
			}), context.Canceled)
			if attrValue(attrs.ToSlice(), "http.client.address_class") != "benchmark" || attrValue(attrs.ToSlice(), "http.client.ip_family") != "ipv4" ||
				attrs.HasValue("http.client.connect_ok") || attrs.HasValue("http.client.connect_ms") {
				t.Fatalf("unexpected pending dial: %v", attrs)
			}
		})
	}
}

// Ensure a failed redial after a stale pooled connection never reports the old peer or reuse state.
func TestTransportTraceRedial(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/warmup" {
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	for _, phase := range []string{"dns", "tcp"} {
		t.Run(phase, func(t *testing.T) {
			var dials atomic.Int32
			failure := errors.New("redial failed")
			base := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if dials.Add(1) == 1 {
					return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
				}
				hooks := httptrace.ContextClientTrace(ctx)
				if phase == "dns" {
					hooks.DNSStart(httptrace.DNSStartInfo{Host: "example.test"})
					hooks.DNSDone(httptrace.DNSDoneInfo{Err: failure})
				} else {
					hooks.ConnectStart(network, "198.18.0.1:80")
					hooks.ConnectDone(network, "198.18.0.1:80", failure)
				}

				return nil, failure
			}}
			defer base.CloseIdleConnections()
			client := http.Client{Transport: base}
			resp, err := client.Get("http://example.test/warmup")
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()

			attrs := traceFailedRequest(t, base, failure)
			count, _ := attrs.Value("http.client.get_conn_count")
			if count.AsInt64() != 2 || attrs.HasValue("http.client.connection_reused") || attrs.HasValue("http.client.request_serialized") {
				t.Fatalf("unexpected retry state: %v", attrs)
			}
			if phase == "dns" {
				if attrs.HasValue("http.client.address_class") || attrs.HasValue("http.client.ip_family") || attrs.HasValue("http.client.connect_ms") {
					t.Fatalf("unexpected peer before dial: %v", attrs)
				}
			} else if success, ok := attrs.Value("http.client.connect_ok"); !ok || success.AsBool() || !attrs.HasValue("http.client.connect_ms") ||
				attrValue(attrs.ToSlice(), "http.client.address_class") != "benchmark" {
				t.Fatalf("unexpected failed redial: %v", attrs)
			}
		})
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
			hooks, finish := transportTrace(req, span)
			hooks.ConnectStart("tcp", tc.target)
			hooks.ConnectDone("tcp", tc.target, context.DeadlineExceeded)
			finish()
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
