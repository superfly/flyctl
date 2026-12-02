package ssh

import (
	"context"
	"errors"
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

func TestSelectMachineAfterListRateLimit(t *testing.T) {
	for _, tc := range []struct {
		name, message                 string
		selectFlag                    bool
		currentInstance, currentState string
		cached, staleNegative         bool
		wantSummary, wantSuccess      bool
	}{
		{name: "single-region response", message: "rate limited", currentInstance: "first", wantSummary: true, wantSuccess: true},
		{name: "fanout response", message: "resource_exhausted: rate limit exceeded", currentInstance: "first", wantSummary: true, wantSuccess: true},
		{name: "cached row is stopped", message: "rate limited", staleNegative: true, wantSummary: true},
		{name: "stopped after summary", message: "rate limited", currentInstance: "first", currentState: "stopped", wantSummary: true},
		{name: "replacement", message: "rate limited", currentInstance: "replacement", wantSummary: true},
		{name: "unreachable host with cached config", message: "rate limited", currentInstance: "first", cached: true, wantSummary: true},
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
					return &current, nil
				},
			}
			got, err := selectMachine(flapsutil.NewContextWithClient(ctx, client), &flaps.App{Name: "demo"})
			if tc.wantSummary {
				require.Equal(t, 1, summaries)
				if tc.staleNegative {
					require.Zero(t, gets)
					require.ErrorContains(t, err, tc.message)
				} else {
					require.Equal(t, 1, gets)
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
