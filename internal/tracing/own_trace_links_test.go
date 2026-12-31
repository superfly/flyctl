package tracing

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// Ensure links that only point back into a span's own trace aren't exported,
// and that the rest of the span and its other links are.
func TestOwnTraceLinksExport(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := newTracerProvider(exporter, resource.Empty())
	defer provider.Shutdown(context.Background())

	_, span := provider.Tracer("test").Start(t.Context(), "flaps.machine_get")
	link := func(traceID trace.TraceID, spanID byte, attrs ...attribute.KeyValue) trace.Link {
		return trace.Link{
			SpanContext: trace.NewSpanContext(trace.SpanContextConfig{TraceID: traceID, SpanID: trace.SpanID{spanID}}),
			Attributes:  attrs,
		}
	}
	own, other := span.SpanContext().TraceID(), trace.TraceID{1}
	span.AddLink(link(own, 1))
	span.AddLink(link(other, 2))
	span.AddLink(link(own, 3, attribute.String("reason", "retry")))
	span.SetAttributes(attribute.String("request.id", "abc"))
	span.SetStatus(codes.Error, "failed")
	span.End()

	_, only := provider.Tracer("test").Start(t.Context(), "flaps.machine_list")
	only.AddLink(link(only.SpanContext().TraceID(), 4))
	only.End()
	require.NoError(t, provider.ForceFlush(t.Context()))

	spans := exporter.GetSpans()
	require.Len(t, spans, 2)
	var linked []trace.SpanID
	for _, link := range spans[0].Links {
		linked = append(linked, link.SpanContext.SpanID())
	}
	require.Equal(t, []trace.SpanID{{2}, {3}}, linked)
	require.Equal(t, "flaps.machine_get", spans[0].Name)
	require.Equal(t, span.SpanContext(), spans[0].SpanContext)
	require.Equal(t, "abc", attrValue(spans[0].Attributes, "request.id"))
	require.Equal(t, codes.Error, spans[0].Status.Code)
	require.Equal(t, "flaps.machine_list", spans[1].Name)
	require.Empty(t, spans[1].Links)
}
