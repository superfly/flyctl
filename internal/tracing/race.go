package tracing

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// ErrRaceDecided is the cancellation cause of the calls that lost a race; see
// WithRace.
var ErrRaceDecided = fmt.Errorf("another call already gave the answer: %w", context.Canceled)

type raceKey struct{}

// WithRace returns a context for calls that run side by side when the first
// answer is enough. Calling decided cancels the calls that are still running.
// Spans that end as errors after that aren't exported.
func WithRace(ctx context.Context) (race context.Context, decided func()) {
	ctx, cancel := context.WithCancelCause(ctx)

	return context.WithValue(ctx, raceKey{}, true), func() { cancel(ErrRaceDecided) }
}

// lostRaceSpanFilter keeps failed spans from being exported when their race was
// decided before they ended. Every other span in a race is exported: the ones
// that succeed, that fail before there is an answer, or that are cut short by a
// timeout or Ctrl-C.
type lostRaceSpanFilter struct {
	sdktrace.SpanProcessor
	racing sync.Map // the context of each open span in a race, by span ID
}

func (f *lostRaceSpanFilter) OnStart(ctx context.Context, span sdktrace.ReadWriteSpan) {
	if ctx.Value(raceKey{}) != nil {
		f.racing.Store(span.SpanContext().SpanID(), ctx)
	}
	f.SpanProcessor.OnStart(ctx, span)
}

func (f *lostRaceSpanFilter) OnEnd(span sdktrace.ReadOnlySpan) {
	if ctx, ok := f.racing.LoadAndDelete(span.SpanContext().SpanID()); ok &&
		span.Status().Code == codes.Error &&
		errors.Is(context.Cause(ctx.(context.Context)), ErrRaceDecided) {
		return
	}
	f.SpanProcessor.OnEnd(span)
}
