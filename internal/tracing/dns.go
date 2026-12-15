package tracing

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type httpAttemptKey struct{}

// WithHTTPAttemptCounter scopes resend counts to one logical API request.
// Both the HTTP client and Flaps can retry it. Never share across operations.
func WithHTTPAttemptCounter(ctx context.Context) context.Context {
	return context.WithValue(ctx, httpAttemptKey{}, new(atomic.Int64))
}

func withDNSTrace(req *http.Request) *http.Request {
	ctx := req.Context()
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return req
	}
	if attempts, ok := ctx.Value(httpAttemptKey{}).(*atomic.Int64); ok {
		span.SetAttributes(attribute.Int64("http.request.resend_count", attempts.Add(1)-1))
	}

	// Each HTTP attempt has its own hooks. A pooled connection may skip DNS.
	var mu sync.Mutex
	var start time.Time
	var target bool
	host := req.URL.Hostname()
	hooks := &httptrace.ClientTrace{
		DNSStart: func(info httptrace.DNSStartInfo) {
			mu.Lock()
			defer mu.Unlock()
			start = time.Now()
			target = strings.EqualFold(info.Host, host)
		},
		DNSDone: func(info httptrace.DNSDoneInfo) {
			mu.Lock()
			defer mu.Unlock()
			if start.IsZero() {
				return
			}
			elapsed := time.Since(start)
			start = time.Time{}
			var v4, v6 int
			for _, addr := range info.Addrs {
				if addr.IP.To4() != nil {
					v4++
				} else if addr.IP.To16() != nil {
					v6++
				}
			}
			result, resolver := dnsOutcome(info.Err)
			span.AddEvent("http.client.dns", trace.WithAttributes(
				attribute.Float64("dns.duration_ms", elapsed.Seconds()*1000),
				attribute.Bool("dns.request_host", target),
				attribute.Int("dns.ipv4_count", v4),
				attribute.Int("dns.ipv6_count", v6),
				attribute.Bool("dns.coalesced", info.Coalesced),
				attribute.String("dns.result", result),
				attribute.Bool("dns.timeout", result == "timeout"),
				attribute.String("dns.resolver_class", resolver),
			))
		},
	}

	return req.WithContext(httptrace.WithClientTrace(ctx, hooks))
}

func dnsOutcome(err error) (string, string) {
	if err == nil {
		return "ok", "unknown"
	}
	resolver := "unknown"
	var dns *net.DNSError
	if errors.As(err, &dns) {
		// The system resolver may omit Server. Never export the address or
		// infer which resolver implementation was used from a missing value.
		if server, err := netip.ParseAddrPort(dns.Server); err == nil {
			ip := server.Addr().Unmap()
			switch {
			case ip.IsLoopback():
				resolver = "loopback"
			case ip.IsPrivate():
				resolver = "private"
			case ip.IsLinkLocalUnicast():
				resolver = "link_local"
			case ip.IsGlobalUnicast():
				resolver = "global"
			}
		}
	}
	var networkErr net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled", resolver
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &networkErr) && networkErr.Timeout():
		return "timeout", resolver
	case dns != nil && dns.IsNotFound:
		return "not_found", resolver
	case dns != nil && dns.IsTemporary:
		return "temporary", resolver
	default:
		return "other", resolver
	}
}
