package ssh

import (
	"context"
	"errors"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"net/http"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/iostreams"
)

// Ensure the terminal confirmation is distinct from retried rate limits and stale summary data.
func TestSelectMachineAfterListRateLimit(t *testing.T) {
	for _, tc := range []struct {
		name, message                 string
		selectFlag                    bool
		currentInstance, currentState string
		cached, staleNegative         bool
		getRateLimits, getStatus      int
		wantSummary, wantSuccess      bool
		wantGets                      int
	}{
		{name: "single-region response", message: "rate limited", currentInstance: "first", wantSummary: true, wantSuccess: true, wantGets: 1},
		{name: "fanout response", message: "resource_exhausted: rate limit exceeded", currentInstance: "first", wantSummary: true, wantSuccess: true, wantGets: 1},
		{name: "confirmation rate limited once", message: "rate limited", currentInstance: "first", getRateLimits: 1, wantSummary: true, wantSuccess: true, wantGets: 2},
		{name: "confirmation remains rate limited", message: "rate limited", currentInstance: "first", getRateLimits: 3, wantSummary: true, wantGets: 3},
		{name: "confirmation server error", message: "rate limited", currentInstance: "first", getStatus: http.StatusInternalServerError, wantSummary: true, wantGets: 1},
		{name: "cached row is stopped", message: "rate limited", staleNegative: true, wantSummary: true},
		{name: "stopped after summary", message: "rate limited", currentInstance: "first", currentState: "stopped", wantSummary: true, wantGets: 1},
		{name: "replacement", message: "rate limited", currentInstance: "replacement", wantSummary: true, wantGets: 1},
		{name: "unreachable host with cached config", message: "rate limited", currentInstance: "first", cached: true, wantSummary: true, wantGets: 1},
		{name: "interactive picker", message: "rate limited", selectFlag: true},
		{name: "other throttle", message: "too many requests"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := pflag.NewFlagSet("ssh", pflag.ContinueOnError)
			flags.String("machine", "", "")
			flags.String("process-group", "", "")
			flags.String("region", "iad", "")
			flags.Bool("select", tc.selectFlag, "")
			streams, _, _, _ := iostreams.Test()
			ctx := flag.NewContext(iostreams.NewContext(t.Context(), streams), flags)
			row := fly.Machine{ID: "target", InstanceID: "first", Region: "iad", State: "started", IncompleteConfig: &fly.MachineConfig{}}
			if tc.staleNegative {
				row.State = "stopped"
			}
			release := row
			release.ID = "release"
			release.IncompleteConfig = &fly.MachineConfig{Metadata: map[string]string{"fly_process_group": "fly_app_release_command"}}
			other := row
			other.ID = "other"
			other.Region = "ord"
			current := row
			current.InstanceID = tc.currentInstance
			if tc.currentState != "" {
				current.State = tc.currentState
			}
			if !tc.cached {
				current.Config = &fly.MachineConfig{}
				current.IncompleteConfig = nil
			}
			summaries, gets := 0, 0
			client := &mock.FlapsClient{
				ListActiveFunc: func(context.Context, string) ([]*fly.Machine, error) {
					return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusTooManyRequests, OriginalError: errors.New(tc.message)}
				},
				ListFunc: func(_ context.Context, app, query string) ([]*fly.Machine, error) {
					summaries++
					require.Equal(t, "demo", app)
					require.Equal(t, "summary=true", query)
					return []*fly.Machine{&release, &other, &row}, nil
				},
				GetFunc: func(_ context.Context, app, id string) (*fly.Machine, error) {
					gets++
					require.Equal(t, "demo", app)
					require.Equal(t, row.ID, id)
					if gets <= tc.getRateLimits {
						return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusTooManyRequests, OriginalError: errors.New("rate limited")}
					}
					if tc.getStatus != 0 {
						return nil, &flaps.FlapsError{ResponseStatusCode: tc.getStatus, OriginalError: errors.New("server error")}
					}

					return &current, nil
				},
			}
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			ctx, span := provider.Tracer("test").Start(ctx, "select_machine")
			got, err := selectMachine(flapsutil.NewContextWithClient(ctx, client), &flaps.App{Name: "demo"})
			span.End()
			attrs := map[string]any{}
			for _, a := range recorder.Ended()[0].Attributes() {
				attrs[string(a.Key)] = a.Value.AsInterface()
			}
			want := map[string]any{}
			if gets > 0 {
				want["ssh.machine_lookup.confirmation_attempts"] = int64(gets)
				switch {
				case tc.getRateLimits == 3:
					want["ssh.machine_lookup.result"] = "confirmation_error"
					want["ssh.machine_lookup.http_status_code"] = int64(429)
				case tc.getStatus != 0:
					want["ssh.machine_lookup.result"] = "confirmation_error"
					want["ssh.machine_lookup.http_status_code"] = int64(tc.getStatus)
				case !tc.wantSuccess:
					want["ssh.machine_lookup.result"] = "summary_mismatch"
				}
			}
			require.Equal(t, want, attrs)
			if tc.wantSummary {
				require.Equal(t, 1, summaries)
				if tc.staleNegative {
					require.Zero(t, gets)
					require.ErrorContains(t, err, tc.message)
				} else {
					require.Equal(t, tc.wantGets, gets)
				}
			} else {
				require.Zero(t, summaries)
				require.Zero(t, gets)
			}
			if tc.wantSuccess {
				require.NoError(t, err)
				require.Same(t, &current, got)
			} else {
				require.Error(t, err)
				require.Nil(t, got)
			}
		})
	}
}

func TestGetMachineAfterRateLimitStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	gets := 0
	client := &mock.FlapsClient{
		GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
			gets++
			cancel()
			return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusTooManyRequests, OriginalError: errors.New("rate limited")}
		},
	}

	got, err := getMachineAfterRateLimit(ctx, client, "demo", "target")
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, got)
	require.Equal(t, 1, gets)
}

func TestSummarySelectionPreservesConfirmedAppMismatch(t *testing.T) {
	flags := pflag.NewFlagSet("ssh", pflag.ContinueOnError)
	flags.String("machine", "target", "")
	flags.Bool("select", false, "")
	streams, _, _, _ := iostreams.Test()
	ctx := flag.NewContext(iostreams.NewContext(t.Context(), streams), flags)
	ctx = flyutil.NewContextWithClient(ctx, &mock.Client{GetMachineFunc: func(_ context.Context, id string) (*fly.GqlMachine, error) {
		require.Equal(t, "target", id)
		return &fly.GqlMachine{App: &fly.AppCompact{Name: "other-app"}}, nil
	}})
	client := &mock.FlapsClient{
		ListActiveFunc: func(context.Context, string) ([]*fly.Machine, error) {
			return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusTooManyRequests, OriginalError: errors.New("rate limited")}
		},
		ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) { return nil, nil },
	}
	got, err := selectMachine(flapsutil.NewContextWithClient(ctx, client), &flaps.App{Name: "demo"})
	require.Nil(t, got)
	require.ErrorContains(t, err, "belongs to app other-app")
	require.Equal(t, tracing.WorkflowErrorSSHMachineAppMismatch, tracing.WorkflowErrorCodeFor(err))
}

// Ensure cancellation survives both summary-list selection and live confirmation
// after rate limiting; the earlier 429 cannot replace the returned cause.
func TestSummarySelectionPreservesCancellation(t *testing.T) {
	for _, where := range []string{"summary list", "target lookup", "confirmation"} {
		t.Run(where, func(t *testing.T) {
			flags := pflag.NewFlagSet("ssh", pflag.ContinueOnError)
			flags.String("machine", "target", "")
			flags.String("region", "", "")
			flags.String("process-group", "", "")
			flags.Bool("select", false, "")
			streams, _, _, _ := iostreams.Test()
			ctx := flag.NewContext(iostreams.NewContext(t.Context(), streams), flags)
			ctx = flyutil.NewContextWithClient(ctx, &mock.Client{GetMachineFunc: func(context.Context, string) (*fly.GqlMachine, error) { return nil, context.Canceled }})
			client := &mock.FlapsClient{
				ListActiveFunc: func(context.Context, string) ([]*fly.Machine, error) {
					return nil, &flaps.FlapsError{ResponseStatusCode: 429, OriginalError: errors.New("rate limited")}
				},
				ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
					if where == "summary list" {
						return nil, context.Canceled
					}
					if where == "target lookup" {
						return nil, nil
					}

					return []*fly.Machine{{ID: "target", InstanceID: "current", State: "started", IncompleteConfig: &fly.MachineConfig{}}}, nil
				},
				GetFunc: func(context.Context, string, string) (*fly.Machine, error) { return nil, context.Canceled },
			}
			got, err := selectMachine(flapsutil.NewContextWithClient(ctx, client), &flaps.App{Name: "demo"})
			require.Nil(t, got)
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, tracing.WorkflowErrorCanceled, tracing.WorkflowErrorCodeFor(err))
		})
	}
}
