package imgsrc

import (
	"context"
	"errors"

	"github.com/superfly/flyctl/internal/tracing"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// BuildKit gets the gRPC tracer provider from the active span at client construction.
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
		span = buildkitTransportSpan{
			Span:           span,
			readinessProbe: isReadinessProbe(ctx),
			session:        name == "moby.buildkit.v1.Control/Session",
		}
		ctx = trace.ContextWithSpan(ctx, span)
	}
	if name == "moby.buildkit.v1.Control/Solve" {
		span = buildkitSolveSpan{Span: span, ctx: ctx}
		ctx = trace.ContextWithSpan(ctx, span)
	}

	return ctx, span
}

type readinessProbeKey struct{}

// withReadinessProbe marks a ListWorkers call as a check on whether a new
// Depot worker is ready yet.
func withReadinessProbe(ctx context.Context) context.Context {
	return context.WithValue(ctx, readinessProbeKey{}, true)
}

func isReadinessProbe(ctx context.Context) bool {
	probe, _ := ctx.Value(readinessProbeKey{}).(bool)

	return probe
}

type solveContextKey struct{}
type solveContexts struct {
	caller, group context.Context
}

// The build and display share an errgroup. BuildKit creates its own child
// contexts below it. Keep both boundaries observable until the RPC returns.
func withSolveContexts(group, caller context.Context) context.Context {
	return context.WithValue(group, solveContextKey{}, solveContexts{caller: caller, group: group})
}

func solveContextState(ctx context.Context) string {
	cause := context.Cause(ctx)
	switch {
	case cause == nil:
		return "active"
	case errors.Is(cause, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(cause, context.Canceled):
		switch cause.Error() {
		case "interrupt signal received", "terminated signal received", "aborted by user":
			return "interrupted"
		}
		return "canceled"
	default:
		return "failure"
	}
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
				// Observe these before errgroup.Wait cancels the group on every exit.
				if parents, ok := s.ctx.Value(solveContextKey{}).(solveContexts); ok {
					s.Span.SetAttributes(
						attribute.String("buildkit.solve.caller_context", solveContextState(parents.caller)),
						attribute.String("buildkit.solve.group_context", solveContextState(parents.group)),
					)
				}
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
