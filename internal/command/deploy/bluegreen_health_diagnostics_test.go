package deploy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Ensure the real concurrent bluegreen health wait snapshots polling, check results and unfinished work without changing outcomes or emitting customer content.
func TestBlueGreenHealthDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, outcome                                                                                   string
		successes, failures, transient, status, unobserved, empty, passing, nonpassing, inFlight, grace int64
	}{
		{name: "recovered", outcome: "passed", successes: 3, failures: 1, transient: 1, status: 503, passing: 1},
		{name: "permanent refusal", outcome: "api_error", failures: 1, status: 403, unobserved: 1},
		{name: "not found refusal", outcome: "api_error", failures: 3, status: 404, unobserved: 1},
		{name: "not found deadline", outcome: "wait_deadline", failures: 1, status: 404, unobserved: 1},
		{name: "empty deadline", outcome: "wait_deadline", successes: 1, empty: 1},
		{name: "nonpassing deadline", outcome: "wait_deadline", successes: 1, nonpassing: 1},
		{name: "grace deadline", outcome: "wait_deadline", unobserved: 1, grace: 1},
		{name: "inflight deadline", outcome: "wait_deadline", unobserved: 1, inFlight: 1},
		{name: "parent canceled", outcome: "parent_canceled", inFlight: 1, unobserved: 1},
		{name: "abort during read", outcome: "aborted", inFlight: 1, unobserved: 1},
		{name: "skipped", outcome: "passed"},
		{name: "no checks", outcome: "passed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			previous := otel.GetTracerProvider()
			otel.SetTracerProvider(provider)
			t.Cleanup(func() { otel.SetTracerProvider(previous); _ = provider.Shutdown(context.Background()) })
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			const sensitive = "synthetic-private-check-and-error-body"
			calls := atomic.Int64{}
			abort := make(chan struct{})
			client := &mockFlapsClient{GetFunc: func(readCtx context.Context, _, _ string) (*fly.Machine, error) {
				call := calls.Add(1)
				apiError := func(status int) error {
					return &flaps.FlapsError{ResponseStatusCode: status, OriginalError: errors.New(sensitive), ResponseBody: []byte(sensitive)}
				}
				switch tc.name {
				case "recovered":
					switch call {
					case 1:
						return nil, apiError(http.StatusServiceUnavailable)
					case 2:
						return &fly.Machine{}, nil
					case 3:
						return &fly.Machine{Checks: []*fly.MachineCheckStatus{{Name: sensitive, Status: fly.Critical}}}, nil
					}
				case "permanent refusal":
					return nil, apiError(http.StatusForbidden)
				case "not found refusal", "not found deadline":
					return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusNotFound, OriginalError: flaps.ErrFlapsNotFound}
				case "parent canceled":
					cancel()
					<-readCtx.Done()

					return nil, readCtx.Err()
				case "abort during read":
					close(abort)
					<-readCtx.Done()

					return nil, readCtx.Err()
				case "empty deadline":
					return &fly.Machine{}, nil
				case "nonpassing deadline":
					return &fly.Machine{Checks: []*fly.MachineCheckStatus{{Name: sensitive, Status: fly.Critical}}}, nil
				case "inflight deadline":
					<-readCtx.Done()

					return nil, readCtx.Err()
				}

				return &fly.Machine{Checks: []*fly.MachineCheckStatus{{Name: sensitive, Status: fly.Passing}}}, nil
			}}
			bg := newBlueGreenStrategy(client, 1)
			defer bg.ctrlcHook.Done()
			bg.aborted = abort
			bg.greenMachines = bg.blueMachines
			interval, grace := time.Millisecond, time.Duration(0)
			bg.timeout = time.Second
			if tc.name == "not found refusal" {
				bg.timeout = 4 * time.Second
			}
			if strings.Contains(tc.name, "deadline") {
				bg.timeout = 100 * time.Millisecond
				interval = 2 * time.Second
			}
			if tc.name == "grace deadline" {
				grace = 500 * time.Millisecond
			}
			cfg := &fly.MachineConfig{Checks: map[string]fly.MachineCheck{sensitive: {Interval: &fly.Duration{Duration: interval}, GracePeriod: &fly.Duration{Duration: grace}}}}
			if tc.name == "no checks" {
				cfg.Checks = nil
			}
			bg.greenMachines[0].launchInput.Config = cfg
			bg.greenMachines[0].leasableMachine.Machine().Config = cfg
			if tc.name == "skipped" {
				bg.greenMachines[0].launchInput.SkipLaunch = true
			}
			err := bg.WaitForGreenMachinesToBeHealthy(ctx)
			switch tc.outcome {
			case "passed":
				require.NoError(t, err)
			case "wait_deadline":
				require.ErrorIs(t, err, ErrWaitTimeout)
			case "aborted":
				require.ErrorIs(t, err, ErrAborted)
			case "parent_canceled":
				require.ErrorIs(t, err, context.Canceled)
			default:
				require.Error(t, err)
			}
			attrs := map[string]any{}
			for _, span := range recorder.Ended() {
				if span.Name() == "green_machines_health_wait" {
					for _, attr := range span.Attributes() {
						if strings.HasPrefix(string(attr.Key), "health.") {
							attrs[string(attr.Key)] = attr.Value.AsInterface()
							require.NotContains(t, fmt.Sprint(attr.Value.AsInterface()), sensitive)
						}
					}
				}
			}
			skipped := int64(0)
			if tc.name == "no checks" || tc.name == "skipped" {
				skipped = 1
			}
			require.Equal(t, skipped, attrs["health.machines.skipped"])
			require.Equal(t, 1-skipped, attrs["health.machines.configured"])
			require.Equal(t, int64(0), attrs["health.poll.context_error_count"])
			require.Equal(t, tc.outcome, attrs["health.wait.outcome"])
			require.Equal(t, tc.successes, attrs["health.poll.success_count"])
			require.Equal(t, tc.failures, attrs["health.poll.error_count"])
			require.Equal(t, tc.transient, attrs["health.poll.transient_retry_count"])
			require.Equal(t, tc.status, attrs["health.poll.last_http_error_status"])
			require.Equal(t, tc.inFlight, attrs["health.poll.in_flight"])
			require.Equal(t, tc.grace, attrs["health.poll.grace_pending"])
			require.NotContains(t, attrs, "health.poll.max_interval_ms")
			require.NotContains(t, attrs, "health.poll.max_grace_ms")
			require.Equal(t, tc.unobserved, attrs["health.results.machines_unobserved"])
			require.Equal(t, tc.empty, attrs["health.results.machines_empty"])
			require.Equal(t, tc.passing, attrs["health.results.machines_passing"])
			require.Equal(t, tc.nonpassing, attrs["health.results.machines_nonpassing"])
			require.Equal(t, tc.successes+tc.failures+tc.inFlight, calls.Load())
		})
	}
}

// Ensure cancellation after a refusal cannot replace the error returned by the health coordinator.
func TestBlueGreenRefusalAtCancellation(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	ctx, cancel := context.WithCancel(t.Context())
	_, span := provider.Tracer("test").Start(ctx, "health")
	cancel()
	var d blueGreenHealthDiagnostics
	d.record(ctx, span, &flaps.FlapsError{ResponseStatusCode: http.StatusForbidden})
	span.End()
	require.Contains(t, recorder.Ended()[0].Attributes(), attribute.String("health.wait.outcome", "api_error"))
}
