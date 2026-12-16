package imgsrc

import (
	"context"

	"github.com/superfly/flyctl/internal/tracing"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// BuildKit gets the gRPC tracer provider from the active span at client
// construction, including when the Depot SDK constructs the client.
func buildkitTracingContext(ctx context.Context) context.Context {
	span := trace.SpanFromContext(ctx)
	if !span.SpanContext().IsValid() {
		return ctx
	}
	return trace.ContextWithSpan(ctx, buildkitParentSpan{Span: span})
}

type buildkitParentSpan struct{ trace.Span }

func (s buildkitParentSpan) TracerProvider() trace.TracerProvider {
	return buildkitTracerProvider{TracerProvider: s.Span.TracerProvider()}
}

type buildkitTracerProvider struct{ trace.TracerProvider }

func (p buildkitTracerProvider) Tracer(name string, opts ...trace.TracerOption) trace.Tracer {
	return buildkitTracer{Tracer: p.TracerProvider.Tracer(name, opts...)}
}

type buildkitTracer struct{ trace.Tracer }

func (t buildkitTracer) Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	ctx, span := t.Tracer.Start(ctx, name, opts...)
	if !span.IsRecording() {
		return ctx, span
	}
	switch name {
	case "moby.buildkit.v1.Control/Solve", "moby.buildkit.v1.Control/ListWorkers", "moby.buildkit.v1.Control/Status", "moby.buildkit.v1.Control/Session":
		span = buildkitTransportSpan{Span: span}
		ctx = trace.ContextWithSpan(ctx, span)
	}
	if name == "moby.buildkit.v1.Control/Solve" {
		span = buildkitSolveSpan{Span: span, ctx: ctx}
		ctx = trace.ContextWithSpan(ctx, span)
	}

	return ctx, span
}

type buildkitSolveSpan struct {
	trace.Span
	ctx context.Context
}

func (s buildkitSolveSpan) SetAttributes(attrs ...attribute.KeyValue) {
	// gRPC instrumentation sets the final response status before ending the
	// span. Read the actual Solve context before BuildKit's deferred cleanup,
	// which cancels it even on success.
	for _, attr := range attrs {
		if attr.Key == "rpc.response.status_code" {
			switch attr.Value.AsString() {
			case "CANCELLED", "DEADLINE_EXCEEDED":
				source := "rpc_status"
				if len(tracing.RecordCancellation(s.ctx, s.Span)) > 0 {
					source = "client_context"
				}
				s.Span.SetAttributes(attribute.String("buildkit.solve.cancellation_source", source))
			}
		}
	}
	s.Span.SetAttributes(attrs...)
}
