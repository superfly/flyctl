package machine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestRestartErrors(t *testing.T) {
	timeout := &flaps.FlapsError{ResponseStatusCode: http.StatusRequestTimeout, OriginalError: errors.New("API timeout"), FlyRequestId: "request-id"}
	conflict := &flaps.FlapsError{ResponseStatusCode: http.StatusPreconditionFailed, OriginalError: errors.New("precondition failed")}

	for _, tc := range []struct {
		name          string
		postErr       error
		want          string
		wantRequestID string
	}{
		{"restart 408", fmt.Errorf("failed to restart VM m1: %w", timeout), "restart request timed out before flyctl could confirm the outcome: failed to restart VM m1: API timeout", "request-id"},
		{"precondition", conflict, "could not stop machine m1: precondition failed", ""},
		{"untyped 408", errors.New("408"), "could not stop machine m1: 408", ""},
		{"client deadline", context.DeadlineExceeded, "could not stop machine m1: context deadline exceeded", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			posts := 0
			client := &mock.FlapsClient{
				RestartFunc: func(context.Context, string, fly.RestartMachineInput, string) error {
					posts++
					return tc.postErr
				},
			}
			ios, _, stdout, _ := iostreams.Test()
			ctx := flapsutil.NewContextWithClient(iostreams.NewContext(t.Context(), ios), client)
			err := Restart(ctx, "app", &fly.Machine{ID: "m1"}, &fly.RestartMachineInput{}, "nonce")
			require.EqualError(t, err, tc.want)
			require.Equal(t, 1, posts)
			require.NotContains(t, stdout.String(), "restarted successfully")
			require.ErrorIs(t, err, tc.postErr)
			require.Equal(t, tc.wantRequestID, flaps.GetErrorRequestID(err))
		})
	}
}

func TestRestartUsesStopConfig(t *testing.T) {
	stopConfig := &fly.StopConfig{
		Signal:  fly.Pointer("SIGTERM"),
		Timeout: fly.MustParseDuration("90s"),
	}

	for _, tc := range []struct {
		name  string
		input fly.RestartMachineInput
		want  fly.RestartMachineInput
	}{
		{
			"no signal or timeout given",
			fly.RestartMachineInput{},
			fly.RestartMachineInput{Signal: "SIGTERM", Timeout: 90 * time.Second},
		},
		{
			"signal given",
			fly.RestartMachineInput{Signal: "SIGKILL"},
			fly.RestartMachineInput{Signal: "SIGKILL", Timeout: 90 * time.Second},
		},
		{
			"timeout given",
			fly.RestartMachineInput{Timeout: 5 * time.Second},
			fly.RestartMachineInput{Signal: "SIGTERM", Timeout: 5 * time.Second},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []fly.RestartMachineInput
			client := &mock.FlapsClient{
				RestartFunc: func(_ context.Context, _ string, in fly.RestartMachineInput, _ string) error {
					got = append(got, in)
					return nil
				},
				WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error { return nil },
			}
			ios, _, _, _ := iostreams.Test()
			ctx := flapsutil.NewContextWithClient(iostreams.NewContext(t.Context(), ios), client)

			// The commands use one input for all Machines, so m1's stop config must not reach the others.
			input := tc.input
			input.SkipHealthChecks = true
			for _, m := range []*fly.Machine{
				{ID: "m1", Config: &fly.MachineConfig{StopConfig: stopConfig}},
				{ID: "m2", Config: &fly.MachineConfig{}},
				{ID: "m3"},
			} {
				require.NoError(t, Restart(ctx, "app", m, &input, "nonce"))
			}

			tc.want.SkipHealthChecks = true
			tc.want.ID = "m1"
			other := tc.input
			other.SkipHealthChecks = true
			m2, m3 := other, other
			m2.ID, m3.ID = "m2", "m3"
			require.Equal(t, []fly.RestartMachineInput{tc.want, m2, m3}, got)
		})
	}
}
