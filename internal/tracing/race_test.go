package tracing

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// Ensure only spans that fail because their race was decided are left out of
// the export.
func TestLostRaceSpansExport(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := newTracerProvider(exporter, resource.Empty())
	defer provider.Shutdown(context.Background())
	tracer := provider.Tracer("test")
	fail := func(span trace.Span) {
		span.SetStatus(codes.Error, "failed")
		span.End()
	}

	race, decided := WithRace(t.Context())
	_, early := tracer.Start(race, "failed before the answer")
	fail(early)
	lostCtx, lost := tracer.Start(race, "lost")
	_, lostRequest := tracer.Start(lostCtx, "lost request")
	ownCtx, cancelOwn := context.WithCancelCause(race)
	_, own := tracer.Start(ownCtx, "failed on its own")
	cancelOwn(errors.New("own failure"))
	_, late := tracer.Start(race, "succeeded after the answer")
	decided()
	fail(lostRequest)
	fail(lost)
	fail(own)
	late.End()

	parent, interrupt := context.WithCancel(t.Context())
	race, decided = WithRace(parent)
	_, interrupted := tracer.Start(race, "interrupted")
	interrupt()
	decided()
	fail(interrupted)

	_, outside := tracer.Start(t.Context(), "outside a race")
	fail(outside)

	require.NoError(t, provider.ForceFlush(t.Context()))
	var exported []string
	for _, span := range exporter.GetSpans() {
		exported = append(exported, span.Name)
	}
	require.Equal(t, []string{
		"failed before the answer",
		"failed on its own",
		"succeeded after the answer",
		"interrupted",
		"outside a race",
	}, exported)
}
