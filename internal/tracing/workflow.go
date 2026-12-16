package tracing

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type workflowContextKey struct{}

// RunWorkflow traces a single command with the existing flyctl trace exporter.
// An unavailable exporter does not prevent the command from running.
func RunWorkflow(ctx context.Context, name, app string, run func(context.Context) error) error {
	provider, err := InitTraceProvider(ctx, app)
	if err != nil {
		return run(ctx)
	}
	ctx, span := CMDSpan(ctx, name)
	if name == "cmd.apps.create" || name == "cmd.apps.destroy" {
		// Give the archive the workflow marker before a lengthy API wait ends.
		_, started := CMDSpan(ctx, "workflow.started", trace.WithAttributes(attribute.String("fly.workflow", name)))
		started.End()
	}
	var once sync.Once
	finish := func(err error) {
		once.Do(func() {
			finishWorkflowSpan(ctx, span, err)
			flush, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			_ = provider.Shutdown(flush)
		})
	}
	err = run(context.WithValue(ctx, workflowContextKey{}, finish))
	finish(err)

	return err
}

// FinishWorkflow ends the observation when an interactive session starts.
func FinishWorkflow(ctx context.Context) {
	if finish, ok := ctx.Value(workflowContextKey{}).(func(error)); ok {
		finish(nil)
	}
}

// WorkflowStep records a phase of a traced workflow. Its error is conveyed as a
// status and a fixed error code because command errors can contain secrets or
// connection strings.
func WorkflowStep[T any](ctx context.Context, name string, run func(context.Context) (T, error)) (T, error) {
	ctx, finish := StartWorkflowPhase(ctx, name)
	result, err := run(ctx)
	finish(err)

	return result, err
}

// WorkflowStepWithCode records the operation fallback before the phase closes,
// so the phase and caller retain the same cause. Specific codes and cancellation win.
func WorkflowStepWithCode[T any](ctx context.Context, name string, code WorkflowErrorCode, run func(context.Context) (T, error)) (T, error) {
	return WorkflowStep(ctx, name, func(ctx context.Context) (T, error) {
		value, err := run(ctx)
		return value, WithWorkflowErrorFallback(err, code)
	})
}

// WorkflowPhaseWithCode is the error-only form of WorkflowStepWithCode.
func WorkflowPhaseWithCode(ctx context.Context, name string, code WorkflowErrorCode, run func(context.Context) error) error {
	_, err := WorkflowStepWithCode(ctx, name, code, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, run(ctx)
	})
	return err
}

// StartWorkflowPhase returns a completion function for a phase that finishes asynchronously.
func StartWorkflowPhase(ctx context.Context, name string) (context.Context, func(error)) {
	if ctx.Value(workflowContextKey{}) == nil {
		return ctx, func(error) {}
	}
	ctx, span := CMDSpan(ctx, "workflow."+name)
	var once sync.Once

	return ctx, func(err error) { once.Do(func() { finishWorkflowSpan(ctx, span, err) }) }
}

func WorkflowPhase(ctx context.Context, name string, run func(context.Context) error) error {
	_, err := WorkflowStep(ctx, name, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, run(ctx)
	})
	return err
}

func finishWorkflowSpan(ctx context.Context, span trace.Span, err error) {
	defer span.End()
	if err != nil {
		recordWireGuardFailure(span, err)
		code := WorkflowErrorCodeFor(err)
		span.SetAttributes(attribute.String("workflow.error.code", code.String()))
		span.SetAttributes(workflowErrorDetails(err)...)
		if code == WorkflowErrorCanceled || code == WorkflowErrorDeadlineExceeded {
			recordWorkflowCancellation(ctx, span)
		}
		span.SetStatus(codes.Error, "workflow operation failed")
	} else {
		span.SetStatus(codes.Ok, "")
	}
}

// Workflow spans can export a fixed cancellation vocabulary. A context's
// arbitrary cause can contain the same private data as a returned error.
func recordWorkflowCancellation(ctx context.Context, span trace.Span) {
	// Observe the current context without attributing who canceled the operation.
	state := "active"
	switch ctx.Err() {
	case context.Canceled:
		state = "canceled"
	case context.DeadlineExceeded:
		state = "deadline_exceeded"
	}
	span.SetAttributes(attribute.String("workflow.cancellation.context_state", state))

	cause := context.Cause(ctx)
	switch {
	case errors.Is(cause, context.DeadlineExceeded):
		span.SetAttributes(attribute.String("context.cause", "context deadline exceeded"), attribute.String("context.cause.type", "deadline"))
	case errors.Is(cause, context.Canceled):
		switch message := cause.Error(); message {
		case "interrupt signal received", "terminated signal received", "aborted by user":
			span.SetAttributes(attribute.String("context.cause", message), attribute.String("context.cause.type", "canceled"))
		}
	}
}
