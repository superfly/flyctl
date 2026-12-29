package tracing

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"testing"

	fly "github.com/superfly/fly-go"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Ensure the retrying client records a timeout and dual-stack recovery on separate HTTP spans.
func TestDNSAcrossHTTPAttempts(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer provider.Shutdown(context.Background())

	var calls, priorHooks int
	inner := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		hooks := httptrace.ContextClientTrace(req.Context())
		if calls == 1 {
			hooks.DNSStart(httptrace.DNSStartInfo{Host: req.URL.Hostname()})
			err := &net.DNSError{Name: req.URL.Hostname(), Server: "[::1]:53", Err: "sensitive", IsTimeout: true, IsTemporary: true}
			hooks.DNSDone(httptrace.DNSDoneInfo{Err: err})

			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: err}
		}
		if calls == 2 {
			hooks.DNSStart(httptrace.DNSStartInfo{Host: req.URL.Hostname()})
			hooks.DNSDone(httptrace.DNSDoneInfo{Coalesced: true, Addrs: []net.IPAddr{
				{IP: net.ParseIP("192.0.2.1")}, {IP: net.ParseIP("2001:db8::1")},
			}})
		}

		return &http.Response{StatusCode: 200, Body: http.NoBody, Header: make(http.Header), Request: req}, nil
	})
	client, err := fly.NewHTTPClient(nil, otelhttp.NewTransport(NewTransport(inner), otelhttp.WithTracerProvider(provider)))
	if err != nil {
		t.Fatal(err)
	}
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		DNSDone: func(httptrace.DNSDoneInfo) { priorHooks++ },
	})
	// The second operation reuses a connection without a DNS lookup.
	for range 2 {
		req, err := http.NewRequestWithContext(WithHTTPAttemptCounter(ctx), http.MethodGet, "https://api.example.test/", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}

	spans := recorder.Ended()
	if len(spans) != 3 || priorHooks != 2 {
		t.Fatalf("got %d spans, %d prior DNS callbacks", len(spans), priorHooks)
	}
	for i, tc := range []struct {
		resends          int64
		result, resolver string
		addresses        int
	}{
		{0, "timeout", "loopback", 0},
		{1, "ok", "unknown", 1},
		{0, "", "", 0},
	} {
		attrs := attribute.NewSet(spans[i].Attributes()...)
		if count, ok := attrs.Value("http.request.resend_count"); !ok || count.AsInt64() != tc.resends {
			t.Errorf("span %d resend count = %v", i, count)
		}
		var lookups []attribute.Set
		for _, event := range spans[i].Events() {
			if event.Name == "http.client.dns" {
				lookups = append(lookups, attribute.NewSet(event.Attributes...))
			}
		}
		if tc.result == "" && len(lookups) == 0 {
			continue
		}
		if tc.result == "" || len(lookups) != 1 {
			t.Fatalf("span %d DNS events = %v", i, lookups)
		}
		duration, ok := lookups[0].Value("dns.duration_ms")
		if !ok || duration.Type() != attribute.FLOAT64 || duration.AsFloat64() < 0 {
			t.Errorf("span %d duration = %v", i, duration)
		}
		want := attribute.NewSet(
			attribute.Float64("dns.duration_ms", duration.AsFloat64()),
			attribute.Bool("dns.request_host", true),
			attribute.Int("dns.ipv4_count", tc.addresses),
			attribute.Int("dns.ipv6_count", tc.addresses),
			attribute.Bool("dns.coalesced", tc.result == "ok"),
			attribute.String("dns.result", tc.result),
			attribute.Bool("dns.timeout", tc.result == "timeout"),
			attribute.String("dns.resolver_class", tc.resolver),
		)
		if !lookups[0].Equals(&want) {
			t.Errorf("span %d DNS attributes = %v", i, lookups[0])
		}
	}
}

// Ensure ambiguous lookup errors never imply a DNS response code or an unobserved resolver.
func TestDNSOutcome(t *testing.T) {
	for _, tc := range []struct {
		err           error
		result, class string
	}{
		{&net.OpError{Err: &net.DNSError{IsNotFound: true}}, "not_found", "unknown"},
		{&net.DNSError{IsTemporary: true, Server: "10.0.0.1:53"}, "temporary", "private"},
		{&net.DNSError{IsTimeout: true, Server: "[fe80::1%en0]:53"}, "timeout", "link_local"},
		{context.DeadlineExceeded, "timeout", "unknown"},
		{context.Canceled, "canceled", "unknown"},
		{errors.New("no such host"), "other", "unknown"},
	} {
		if result, class := dnsOutcome(tc.err); result != tc.result || class != tc.class {
			t.Errorf("dnsOutcome(%v) = %q, %q", tc.err, result, class)
		}
	}
}
