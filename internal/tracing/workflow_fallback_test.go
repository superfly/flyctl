package tracing

import (
	"context"
	"errors"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Ensure an operation fallback reaches both the phase and command, preserving
// specific causes, cancellation, success values and the caller's error chain.
func TestWorkflowOperationFallback(t *testing.T) {
	private := errors.New("private config or credentials")
	for _, tt := range []struct {
		err  error
		code string
	}{
		{private, "machine_configuration_failed"},
		{WithWorkflowErrorCode(private, WorkflowErrorMachineVolumeMissing), "machine_volume_missing"},
		{context.Canceled, "canceled"},
		{nil, ""},
	} {
		t.Run(tt.code, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			old, oldTP := otel.GetTracerProvider(), tp
			otel.SetTracerProvider(provider)
			tp = provider
			t.Cleanup(func() {
				otel.SetTracerProvider(old)
				tp = oldTP
				_ = provider.Shutdown(context.Background())
			})
			err := RunWorkflow(context.Background(), "cmd.machine.update", "private-app", func(ctx context.Context) error {
				value, err := WorkflowStepWithCode(ctx, "prepare_image", WorkflowErrorMachineConfiguration, func(context.Context) (int, error) { return 17, tt.err })
				if value != 17 {
					t.Fatal(value)
				}
				return err
			})
			if !errors.Is(err, tt.err) {
				t.Fatalf("error chain changed: %v", err)
			}
			spans := recorder.Ended()
			if len(spans) != 2 {
				t.Fatalf("wanted phase and command: %d", len(spans))
			}
			for _, span := range spans {
				if attrValue(span.Attributes(), "workflow.error.code") != tt.code || len(span.Events()) != 0 {
					t.Fatal(span)
				}
			}
		})
	}
}
