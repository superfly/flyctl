package tracing

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Ensure nested workflows distinguish a returned cancellation from an expired
// phase or canceled caller context without blaming the user or exporting causes.
func TestWorkflowCancellationContextState(t *testing.T) {
	for _, tc := range []struct {
		name, phaseState, rootState          string
		cancelCaller, phaseDeadline, recover bool
		err                                  error
	}{
		{"returned canceled", "active", "active", false, false, false, context.Canceled},
		{"returned deadline", "active", "active", false, false, false, fmt.Errorf("private-target: %w", context.DeadlineExceeded)},
		{"canceled caller", "canceled", "canceled", true, false, false, context.Canceled},
		{"phase deadline", "deadline_exceeded", "active", false, true, false, context.DeadlineExceeded},
		{"recovered phase", "active", "", false, false, true, context.Canceled},
		{"independent failure", "", "", true, false, false, errors.New("private-token")},
		{"success", "", "", false, false, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			oldProvider, oldTP := otel.GetTracerProvider(), tp
			otel.SetTracerProvider(provider)
			tp = provider
			t.Cleanup(func() {
				otel.SetTracerProvider(oldProvider)
				tp = oldTP
				require.NoError(t, provider.Shutdown(context.Background()))
			})
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			err := RunWorkflow(ctx, "cmd.machine.start", "private-app", func(ctx context.Context) error {
				if tc.cancelCaller {
					cancel(errors.New("private-token"))
				}
				if tc.phaseDeadline {
					var cancelPhase context.CancelFunc
					ctx, cancelPhase = context.WithDeadline(ctx, time.Now().Add(-time.Second))
					defer cancelPhase()
				}
				err := WorkflowPhase(ctx, "request_start", func(context.Context) error { return tc.err })
				if tc.recover {
					return nil
				}

				return err
			})
			if tc.recover || tc.err == nil {
				require.NoError(t, err)
			} else {
				require.True(t, tc.err == err, "returned error changed")
			}
			spans := recorder.Ended()
			require.Len(t, spans, 2)
			for i, span := range spans {
				want := tc.phaseState
				if i == 1 {
					want = tc.rootState
					if tc.recover {
						require.Equal(t, codes.Ok, span.Status().Code)
					}
				}
				require.Equal(t, want, attrValue(span.Attributes(), "workflow.cancellation.context_state"))
				require.Empty(t, span.Events())
				for _, attr := range span.Attributes() {
					require.NotContains(t, attr.Value.Emit(), "private-")
				}
			}
		})
	}
}
