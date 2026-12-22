package tracing

import (
	"context"
	"errors"
	"net"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// LookupTrace links a DNS failure to the next observed attempt and the
// logical lookup result. Keep only bounded labels, never the DNS error.
type LookupTrace struct {
	attempts            int
	dnsAttempt          int
	dnsResult, resolver string
}

type lookupKey struct{}

// StartLookup scopes the counter to a synchronous GetApp or GetOrganization
// call. Count below fly-go's retry layer, including retries hidden from Do.
func StartLookup(ctx context.Context) (context.Context, *LookupTrace) {
	if !trace.SpanFromContext(ctx).IsRecording() {
		return ctx, nil
	}
	l := new(LookupTrace)
	return context.WithValue(ctx, lookupKey{}, l), l
}

func observeLookup(ctx context.Context, err error) {
	l, _ := ctx.Value(lookupKey{}).(*LookupTrace)
	if l == nil {
		return
	}
	l.attempts++
	if err == nil || l.dnsAttempt != 0 {
		return
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		l.dnsAttempt = l.attempts
		l.dnsResult, l.resolver = dnsOutcome(dns)
	}
}

// Finish reports what happened across retry layers without predicting
// which errors a particular version of the HTTP client will retry.
func (l *LookupTrace) Finish(ctx context.Context, operation, decision, phase string, err error, extra ...attribute.KeyValue) {
	if l == nil {
		return
	}
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() || (err == nil && l.attempts <= 1 && l.dnsAttempt == 0) {
		return
	}
	attrs := []attribute.KeyValue{
		attribute.String("lookup.operation", operation),
		attribute.Int("lookup.attempts", l.attempts),
		attribute.String("lookup.eof_recovery", decision),
		attribute.String("lookup.final_phase", phase),
		attribute.Bool("lookup.succeeded", err == nil),
	}
	if l.dnsAttempt != 0 {
		attrs = append(attrs, attribute.String("dns.result", l.dnsResult), attribute.String("dns.resolver_class", l.resolver),
			attribute.Int("lookup.dns_attempt", l.dnsAttempt), attribute.Bool("lookup.retried_after_dns", l.attempts > l.dnsAttempt))
	}
	span.AddEvent("api.lookup.finished", trace.WithAttributes(append(attrs, extra...)...))
}
