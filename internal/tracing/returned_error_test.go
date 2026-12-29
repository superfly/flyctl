package tracing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/superfly/fly-go/flaps"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Ensure a redacted command links the actual returned phase, even after an unrelated retry with identical text.
func TestReturnedWorkflowError(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tracer := trace.NewTracerProvider(trace.WithSpanProcessor(recorder)).Tracer("test")
	ctx := withErrorObservations(context.Background(), "cmd.machine.run")
	ctx, root := tracer.Start(ctx, "cmd.machine.run")
	makeFailure := func() error {
		return fmt.Errorf("private input: %w", &flaps.FlapsError{ResponseStatusCode: 422, ResponseBody: []byte("sensitive body")})
	}
	original := makeFailure()
	childCtx, child := tracer.Start(ctx, "workflow.create_machine")
	finishWorkflowSpan(childCtx, child, original)
	retryCtx, retry := tracer.Start(ctx, "workflow.create_machine")
	finishWorkflowSpan(retryCtx, retry, makeFailure())
	finishWorkflowSpan(ctx, root, fmt.Errorf("private command: %w", original))
	got := recorder.Ended()[2]
	if len(got.Events()) != 0 || strings.Contains(fmt.Sprint(got.Attributes()), "private") || strings.Contains(fmt.Sprint(got.Attributes()), "sensitive") {
		t.Fatal("exported private data")
	}
	linked := attrValue(got.Attributes(), "failure.observed_span_ids") == child.SpanContext().SpanID().String()
	if !linked || returnedValue(got.Attributes(), "failure.flaps_status") != "422" || attrValue(got.Attributes(), "failure.context_state") != "active" {
		t.Fatalf("attributes %v", got.Attributes())
	}
}

// Ensure wrapped joins and caller cancellation cannot borrow status or span IDs from a different branch.
func TestReturnedWorkflowJoin(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tracer := trace.NewTracerProvider(trace.WithSpanProcessor(recorder)).Tracer("test")
	ctx, cancel := context.WithCancel(withErrorObservations(context.Background(), "cmd.scale.count"))
	defer cancel()
	ctx, root := tracer.Start(ctx, "cmd.scale.count")
	phaseCtx, phase := tracer.Start(ctx, "workflow.apply_scale")
	failed := fmt.Errorf("failed: %w", &flaps.FlapsError{ResponseStatusCode: 500})
	finishWorkflowSpan(phaseCtx, phase, failed)
	cancel()
	finishWorkflowSpan(ctx, root, fmt.Errorf("private: %w", errors.Join(failed, context.Canceled)))
	attrs := recorder.Ended()[1].Attributes()
	if returnedValue(attrs, "failure.multiple_causes") != "true" || returnedValue(attrs, "failure.context_state") != "canceled" || returnedValue(attrs, "failure.flaps_status") != "0" || returnedValue(attrs, "failure.observed_span_ids") != "" {
		t.Fatalf("attributes %v", attrs)
	}
}

func returnedValue(attrs []attribute.KeyValue, key string) string {
	for _, a := range attrs {
		if string(a.Key) == key {
			return a.Value.Emit()
		}
	}

	return ""
}

// Ensure deploys retain observations of the returned wrapper, but not a recovered attempt sharing its leaf sentinel.
func TestReturnedDeployError(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tracer := trace.NewTracerProvider(trace.WithSpanProcessor(recorder)).Tracer("test")
	ctx := withErrorObservations(context.Background(), "cmd.deploy")
	ctx, cmd := tracer.Start(ctx, "cmd.deploy")
	shared := errors.New("builder unavailable")
	for _, name := range []string{"old", "returned"} {
		childCtx, child := tracer.Start(ctx, name)
		failure := fmt.Errorf("connection failed: %w", shared)
		RecordError(childCtx, child, failure, "failed")
		child.End()
		if name == "returned" {
			RecordError(ctx, cmd, fmt.Errorf("deploy: %w", failure), "failed")
			cmd.End()
			if got := attrValue(recorder.Ended()[2].Attributes(), "failure.observed_span_ids"); got != child.SpanContext().SpanID().String() {
				t.Fatalf("linked spans %q", got)
			}
		}
	}
}

// Ensure a single live join branch keeps its source, and a later independent failure resets all optional attributes.
func TestReturnedErrorReplacement(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tracer := trace.NewTracerProvider(trace.WithSpanProcessor(recorder)).Tracer("test")
	ctx := withErrorObservations(context.Background(), "cmd.deploy")
	ctx, cmd := tracer.Start(ctx, "cmd.deploy")
	childCtx, child := tracer.Start(ctx, "deployment_readiness")
	failed := fmt.Errorf("wrapper: %w", &flaps.FlapsError{ResponseStatusCode: 429})
	finishWorkflowSpan(childCtx, child, failed)
	RecordError(ctx, cmd, errors.Join(failed, nil), "failed")
	attrs := cmd.(trace.ReadOnlySpan).Attributes()
	if returnedValue(attrs, "failure.flaps_status") != "429" || returnedValue(attrs, "failure.observed_span_ids") != child.SpanContext().SpanID().String() || returnedValue(attrs, "failure.multiple_causes") != "false" {
		t.Fatalf("single error attributes %v", attrs)
	}
	RecordError(ctx, cmd, errors.Join(failed, context.Canceled), "failed")
	cmd.End()
	attrs = recorder.Ended()[1].Attributes()
	if returnedValue(attrs, "failure.flaps_status") != "0" || returnedValue(attrs, "failure.observed_span_ids") != "" || returnedValue(attrs, "failure.multiple_causes") != "true" {
		t.Fatalf("replacement attributes %v", attrs)
	}
}

// Ensure an intact join identifies its returning phase without blaming one of the child errors.
func TestReturnedWholeJoin(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tracer := trace.NewTracerProvider(trace.WithSpanProcessor(recorder)).Tracer("test")
	ctx := withErrorObservations(context.Background(), "cmd.deploy")
	ctx, cmd := tracer.Start(ctx, "cmd.deploy")
	firstCtx, first := tracer.Start(ctx, "first")
	api := &flaps.FlapsError{ResponseStatusCode: 503}
	finishWorkflowSpan(firstCtx, first, api)
	phaseCtx, phase := tracer.Start(ctx, "rollout")
	joined := errors.Join(api, context.DeadlineExceeded)
	finishWorkflowSpan(phaseCtx, phase, joined)
	finishWorkflowSpan(ctx, cmd, fmt.Errorf("deployment: %w", joined))
	attrs := recorder.Ended()[2].Attributes()
	if returnedValue(attrs, "failure.multiple_causes") != "true" || returnedValue(attrs, "failure.flaps_status") != "0" || returnedValue(attrs, "failure.observed_span_ids") != phase.SpanContext().SpanID().String() {
		t.Fatalf("joined error attributes %v", attrs)
	}
}
