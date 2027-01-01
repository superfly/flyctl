package tracing

import (
	"context"
	"net/http"
	"sync"

	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

type failuresOnlyKey struct{}

// WithFailuresOnly returns a context for a routine call that is repeated so
// often that it is only worth exporting when it fails. Spans started from the
// context are left out of the export unless they failed or recorded a failed
// attempt.
func WithFailuresOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, failuresOnlyKey{}, true)
}

// FailuresOnly reports whether ctx comes from WithFailuresOnly.
func FailuresOnly(ctx context.Context) bool {
	return ctx.Value(failuresOnlyKey{}) != nil
}

type failuresOnlySpanFilter struct {
	sdktrace.SpanProcessor
	routine sync.Map // IDs of the open spans to drop if they succeed
}

func (f *failuresOnlySpanFilter) OnStart(ctx context.Context, span sdktrace.ReadWriteSpan) {
	if FailuresOnly(ctx) {
		f.routine.Store(span.SpanContext().SpanID(), struct{}{})
	}
	f.SpanProcessor.OnStart(ctx, span)
}

func (f *failuresOnlySpanFilter) OnEnd(span sdktrace.ReadOnlySpan) {
	if _, ok := f.routine.LoadAndDelete(span.SpanContext().SpanID()); ok && !hadFailure(span) {
		return
	}
	f.SpanProcessor.OnEnd(span)
}

// hadFailure also checks the response status, because fly-go doesn't mark its
// span as failed when the Machines API answers with an error, and the retry
// decisions, because fly-go records one for each failed attempt it retries.
func hadFailure(span sdktrace.ReadOnlySpan) bool {
	if span.Status().Code == codes.Error {
		return true
	}
	for _, attr := range span.Attributes() {
		if attr.Key == "request.status_code" && attr.Value.AsInt64() >= http.StatusBadRequest {
			return true
		}
	}
	for _, event := range span.Events() {
		if event.Name == "http.retry_decision" {
			return true
		}
	}

	return false
}
