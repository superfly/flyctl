package tracing

import (
	"context"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// ownTraceLinkFilter leaves out links from a span to its own trace. The
// Machines API client links every response to the server's span, but the server
// usually continues flyctl's trace, so its span is already nested under the
// request. Links to other traces are still exported.
type ownTraceLinkFilter struct{ sdktrace.SpanExporter }

func (f ownTraceLinkFilter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	filtered := make([]sdktrace.ReadOnlySpan, 0, len(spans))
	for _, span := range spans {
		filtered = append(filtered, withoutOwnTraceLinks(span))
	}

	return f.SpanExporter.ExportSpans(ctx, filtered)
}

type spanWithLinks struct {
	sdktrace.ReadOnlySpan
	links []sdktrace.Link
}

func (s spanWithLinks) Links() []sdktrace.Link { return s.links }

func withoutOwnTraceLinks(span sdktrace.ReadOnlySpan) sdktrace.ReadOnlySpan {
	links := span.Links()
	var kept []sdktrace.Link
	for _, link := range links {
		// A link with attributes says more than where the other span is.
		if link.SpanContext.TraceID() != span.SpanContext().TraceID() || len(link.Attributes) > 0 {
			kept = append(kept, link)
		}
	}
	if len(kept) == len(links) {
		return span
	}

	return spanWithLinks{ReadOnlySpan: span, links: kept}
}
