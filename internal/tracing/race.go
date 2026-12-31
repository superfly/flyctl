package tracing

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// ErrRaceDecided is the cancellation cause of the calls that lost a race; see
// WithRace.
var ErrRaceDecided = fmt.Errorf("another call already gave the answer: %w", context.Canceled)

type raceKey struct{}

// WithRace returns a context for calls that run side by side when the first
// answer is enough. Calling decided cancels the calls that are still running.
// Only errors caused by canceling a losing wait are left out of the export.
func WithRace(ctx context.Context) (race context.Context, decided func()) {
	ctx, cancel := context.WithCancelCause(ctx)

	return context.WithValue(ctx, raceKey{}, true), func() { cancel(ErrRaceDecided) }
}

// Track just the state waits and their HTTP requests. The same context can
// also be used for a separate Machine lookup to verify an update.
type lostRaceSpanFilter struct {
	sdktrace.SpanProcessor
	racing sync.Map // the context of each open span in a race, by span ID
}

func (f *lostRaceSpanFilter) OnStart(ctx context.Context, span sdktrace.ReadWriteSpan) {
	if ctx.Value(raceKey{}) != nil {
		_, inWait := f.racing.Load(span.Parent().SpanID())
		if span.Name() == "flaps.machine_wait" || inWait && span.Name() == "GET" {
			f.racing.Store(span.SpanContext().SpanID(), ctx)
		}
	}
	f.SpanProcessor.OnStart(ctx, span)
}

func (f *lostRaceSpanFilter) OnEnd(span sdktrace.ReadOnlySpan) {
	if ctx, ok := f.racing.LoadAndDelete(span.SpanContext().SpanID()); ok &&
		span.Status().Code == codes.Error &&
		errors.Is(context.Cause(ctx.(context.Context)), ErrRaceDecided) && canceledWait(span) {
		return
	}
	f.SpanProcessor.OnEnd(span)
}

func canceledWait(span sdktrace.ReadOnlySpan) bool {
	if span.DroppedAttributes() != 0 || span.DroppedEvents() != 0 {
		return false
	}
	if span.Name() == "GET" {
		return canceledWaitRequest(span)
	}
	for _, attr := range span.Attributes() {
		if attr.Key == "request.status_code" || attr.Key == "request.retry_reason" ||
			attr.Key == "request.attempt_count" && attr.Value.AsInt64() > 1 {
			return false
		}
	}

	// fly-go records a decision for each retry and for the final transport
	// error. Drop only a single canceled attempt, keeping earlier failures.
	canceled := false
	for _, event := range span.Events() {
		if event.Name != "http.retry_decision" {
			continue
		}
		if canceled || event.DroppedAttributeCount != 0 ||
			!slices.Contains(event.Attributes, attribute.String("http.error.kind", "canceled")) {
			return false
		}
		canceled = true
	}

	return canceled
}

// A canceled body read can overwrite the HTTP error description after
// headers arrived. net/http can also return cancellation over a dial error.
func canceledWaitRequest(span sdktrace.ReadOnlySpan) bool {
	// Prefer the transport's classification over bare otelhttp error text.
	description := span.Status().Description
	canceled := description == context.Canceled.Error() || description == ErrRaceDecided.Error()
	for _, attr := range span.Attributes() {
		switch attr.Key {
		case "http.response.status_code", "http.client.connect_events_dropped":
			return false
		case "http.client.get_conn_count":
			if attr.Value.AsInt64() > 1 {
				return false
			}
		case "http.client.tls_ok", "http.client.request_serialized":
			if !attr.Value.AsBool() {
				return false
			}
		case "http.client.failure.kind":
			kind := attr.Value.AsString()
			canceled = kind == "canceled" || kind == "dns_canceled"
		}
	}
	for _, event := range span.Events() {
		if event.DroppedAttributeCount != 0 {
			return false
		}
		for _, attr := range event.Attributes {
			if attr.Key != "http.client.connect_result" && attr.Key != "dns.result" {
				continue
			}
			switch attr.Value.AsString() {
			case "ok", "pending", "canceled":
			default:
				return false
			}
		}
	}

	return canceled
}
