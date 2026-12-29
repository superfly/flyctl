package machine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/mock"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Ensure real health polling records missing/failing results, API retries and caller deadlines without exposing check or error text.
func TestHealthPollDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		interrupted                                            bool
		name, outcome, state, lastError                        string
		successes, failures, transient, status, total, passing int64
	}{
		{name: "recovered", outcome: "passed", state: "passing", lastError: "http", successes: 3, failures: 1, transient: 1, status: 503, total: 2, passing: 2},
		{name: "transport recovered", outcome: "passed", state: "passing", lastError: "transport", successes: 1, failures: 1, transient: 1, total: 2, passing: 2},
		{name: "empty deadline", outcome: "wait_deadline", state: "empty", lastError: "none", successes: 1, interrupted: true},
		{name: "nonpassing deadline", outcome: "wait_deadline", state: "nonpassing", lastError: "none", successes: 1, interrupted: true, total: 2, passing: 1},
		{name: "parent deadline", outcome: "parent_deadline", state: "empty", lastError: "none", successes: 1, interrupted: true},
		{name: "parent canceled", outcome: "parent_canceled", state: "not_observed", lastError: "none", successes: 1},
		{name: "503 deadline", outcome: "wait_deadline", state: "not_observed", lastError: "http", failures: 1, transient: 1, status: 503, interrupted: true},
		{name: "404 deadline", outcome: "wait_deadline", state: "not_observed", lastError: "http", failures: 1, transient: 1, status: 404},
		{name: "503 last deadline", outcome: "wait_deadline", state: "nonpassing", lastError: "http", successes: 1, failures: 2, transient: 2, status: 503, total: 2, passing: 1, interrupted: true},
		{name: "results last deadline", outcome: "wait_deadline", state: "nonpassing", lastError: "http", successes: 1, failures: 2, transient: 2, status: 503, total: 2, passing: 1, interrupted: true},
		{name: "sleep deadline", outcome: "wait_deadline", state: "nonpassing", lastError: "none", successes: 1, total: 2, passing: 1},
		{name: "changed", outcome: "target_changed", state: "not_observed", lastError: "none", successes: 1},
		{name: "partial deadline", outcome: "wait_deadline", state: "passing", lastError: "none", successes: 2, interrupted: true, total: 1, passing: 1},
		{name: "read deadline", outcome: "api_error", state: "not_observed", lastError: "deadline", failures: 1},
		{name: "permanent API refusal", outcome: "api_error", state: "not_observed", lastError: "http", failures: 1, status: 403},
		{name: "no configured checks", outcome: "not_required", state: "not_observed", lastError: "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			previous := otel.GetTracerProvider()
			otel.SetTracerProvider(provider)
			t.Cleanup(func() { otel.SetTracerProvider(previous); _ = provider.Shutdown(context.Background()) })
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			timeout := time.Second
			if tc.name == "parent deadline" {
				var cancelDeadline context.CancelFunc
				ctx, cancelDeadline = context.WithTimeout(ctx, 100*time.Millisecond)
				defer cancelDeadline()
			} else if strings.Contains(tc.name, "deadline") {
				timeout = 100 * time.Millisecond
			}
			calls := int64(0)
			const sensitive = "synthetic-private-check-output-and-error-body"
			passing := &fly.Machine{ID: "synthetic-machine", State: fly.MachineStateStarted, Checks: []*fly.MachineCheckStatus{{Name: sensitive, Status: fly.Passing}, {Name: "critical", Status: fly.Passing}}}
			nonpassing := &fly.Machine{ID: "synthetic-machine", State: fly.MachineStateStarted, Checks: []*fly.MachineCheckStatus{{Name: sensitive, Status: fly.Passing}, {Name: "critical", Status: fly.Critical}}}
			apiError := func(status int) error {
				return &flaps.FlapsError{ResponseStatusCode: status, OriginalError: errors.New(sensitive), ResponseBody: []byte(sensitive)}
			}
			client := &mock.FlapsClient{GetFunc: func(readCtx context.Context, _, _ string) (*fly.Machine, error) {
				calls++
				switch tc.name {
				case "recovered":
					switch calls {
					case 1:
						return nil, apiError(http.StatusServiceUnavailable)
					case 2:
						return &fly.Machine{ID: "synthetic-machine", State: fly.MachineStateStarted}, nil
					case 3:
						return nonpassing, nil
					default:
						return passing, nil
					}
				case "transport recovered":
					if calls == 1 {
						return nil, &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}
					}
					return passing, nil
				case "503 last deadline", "results last deadline":
					if (calls == 1 && tc.name == "503 last deadline") || (calls == 3 && tc.name == "results last deadline") {
						return nonpassing, nil
					}
					if calls <= 3 {
						return nil, apiError(http.StatusServiceUnavailable)
					}
					<-readCtx.Done()

					return nil, readCtx.Err()
				case "503 deadline":
					if calls == 1 {
						return nil, apiError(http.StatusServiceUnavailable)
					}
					<-readCtx.Done()

					return nil, readCtx.Err()
				case "404 deadline":
					return nil, notFoundErr()
				case "changed":
					return &fly.Machine{ID: "different", State: fly.MachineStateStarted}, nil
				case "partial deadline":
					switch calls {
					case 1:
						return nonpassing, nil
					case 2:
						passing.Checks = passing.Checks[:1]
						return passing, nil
					}
					<-readCtx.Done()

					return nil, readCtx.Err()
				case "read deadline":
					return nil, context.DeadlineExceeded
				case "permanent API refusal":
					return nil, apiError(http.StatusForbidden)
				case "parent canceled":
					cancel()
					return passing, nil
				default:
					if calls == 1 {
						if tc.name == "nonpassing deadline" || tc.name == "sleep deadline" {
							return nonpassing, nil
						}
						return &fly.Machine{ID: "synthetic-machine", State: fly.MachineStateStarted}, nil
					}
					<-readCtx.Done()

					return nil, readCtx.Err()
				}
			}}
			machine := &fly.Machine{ID: "synthetic-machine", Config: &fly.MachineConfig{Checks: map[string]fly.MachineCheck{sensitive: {}}}}
			if tc.name == "no configured checks" {
				machine.Config = nil
			}
			lm := newTestLeasableMachine(client, machine)
			if tc.name == "sleep deadline" {
				lm.retryDelay = func(time.Duration) time.Duration { return time.Minute }
			}
			if tc.name == "404 deadline" {
				machine.Version = "v1"
				lm.retryDelay = func(time.Duration) time.Duration { return time.Minute }
			}
			err := lm.WaitForHealthchecksToPass(ctx, timeout)
			switch tc.outcome {
			case "passed", "not_required":
				require.NoError(t, err)
			case "parent_canceled":
				require.ErrorIs(t, err, context.Canceled)
			case "wait_deadline", "parent_deadline":
				require.ErrorIs(t, err, context.DeadlineExceeded)
			default:
				require.Error(t, err)
			}
			wantCalls := tc.successes + tc.failures
			if tc.interrupted || tc.name == "sleep deadline" {
				wantCalls++
			}
			require.Equal(t, wantCalls, calls)
			attrs := map[string]any{}
			for _, span := range recorder.Ended() {
				if span.Name() == "wait_for_healthchecks" {
					for _, attr := range span.Attributes() {
						if strings.HasPrefix(string(attr.Key), "health.") {
							attrs[string(attr.Key)] = attr.Value.AsInterface()
							require.NotContains(t, fmt.Sprint(attr.Value.AsInterface()), sensitive)
						}
					}
				}
			}
			if tc.name == "partial deadline" {
				require.Equal(t, int64(1), attrs["health.results.pending"])
			}
			switch tc.name {
			case "503 last deadline":
				require.Equal(t, int64(2), attrs["health.poll.consecutive_errors"])
			case "results last deadline":
				require.Equal(t, int64(0), attrs["health.poll.consecutive_errors"])
			}
			require.Equal(t, tc.interrupted, attrs["health.poll.interrupted"])
			require.Equal(t, tc.outcome, attrs["health.wait.outcome"])
			require.Equal(t, tc.successes, attrs["health.poll.success_count"])
			require.Equal(t, tc.failures, attrs["health.poll.error_count"])
			require.Equal(t, tc.transient, attrs["health.poll.transient_error_count"])
			require.Equal(t, tc.lastError, attrs["health.poll.last_error_kind"])
			require.Equal(t, tc.status, attrs["health.poll.last_http_error_status"])
			require.Equal(t, tc.state, attrs["health.results.last_state"])
			require.Equal(t, tc.state != "not_observed", attrs["health.results.observed"])
			require.Equal(t, tc.total, attrs["health.results.last_total"])
			require.Equal(t, tc.passing, attrs["health.results.last_passing"])
			require.Equal(t, tc.total-tc.passing, attrs["health.results.last_nonpassing"])
		})
	}
}
