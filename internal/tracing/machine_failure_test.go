package tracing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Ensure a returned planning failure retains its operation without leaking user inputs or changing fallback and error identity.
func TestMachineFailureSite(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tracer := trace.NewTracerProvider(trace.WithSpanProcessor(recorder)).Tracer("test")
	ctx := context.WithValue(context.Background(), workflowContextKey{}, func(error) {})
	ctx, phase := tracer.Start(ctx, "workflow.apply_scale")
	cause := errors.New("private configuration")
	original := fmt.Errorf("private group: %w", cause)
	if MachineFailureSite(ctx, "scale.plan", original) != original {
		t.Fatal("changed return value")
	}
	finishWorkflowSpan(ctx, phase, WithWorkflowErrorFallback(original, WorkflowErrorScaleApply))
	span := recorder.Ended()[0]
	if attrValue(span.Attributes(), "workflow.failure.site") != "scale.plan" || attrValue(span.Attributes(), "workflow.error.code") != WorkflowErrorScaleApply.String() ||
		strings.Contains(fmt.Sprint(span.Attributes()), "private") || len(span.Events()) != 0 {
		t.Fatalf("unexpected phase attributes %v", span.Attributes())
	}
}

// Ensure arbitrary site names, successful calls and non-workflow spans never record a failure marker.
func TestMachineFailureSiteScope(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tracer := trace.NewTracerProvider(trace.WithSpanProcessor(recorder)).Tracer("test")
	ctx, span := tracer.Start(context.Background(), "other")
	err := errors.New("private")
	if MachineFailureSite(ctx, "machine.mounts", err) != err {
		t.Fatal("changed non-workflow error")
	}
	ctx = context.WithValue(ctx, workflowContextKey{}, func(error) {})
	if MachineFailureSite(ctx, "secret.example", err) != err || MachineFailureSite(ctx, "machine.files", nil) != nil {
		t.Fatal("changed error")
	}
	span.End()
	if len(recorder.Ended()[0].Attributes()) != 0 {
		t.Fatal("unexpected telemetry")
	}
}
