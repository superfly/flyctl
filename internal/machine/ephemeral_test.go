package machine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

// Ensure cleanup survives cancellation and each request has time for the server to respond.
func TestEphemeralCleanupAfterCancellation(t *testing.T) {
	streams, _, _, stderr := iostreams.Test()
	ctx, cancel := context.WithCancel(iostreams.NewContext(t.Context(), streams))
	defer cancel()
	var calls []string
	var stopCtx context.Context
	client := &mock.FlapsClient{
		StopFunc: func(ctx context.Context, app string, in fly.StopMachineInput, _ string) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			stopCtx = ctx
			deadline, hasDeadline := ctx.Deadline()
			require.True(t, hasDeadline)
			require.Greater(t, time.Until(deadline), in.Timeout.Duration)
			require.Equal(t, "app", app)
			require.Equal(t, "m1", in.ID)
			calls = append(calls, "stop")

			return nil
		},
		WaitFunc: func(ctx context.Context, app string, id string, _ ...flaps.WaitOption) error {
			require.ErrorIs(t, stopCtx.Err(), context.Canceled)
			require.NoError(t, ctx.Err())
			deadline, hasDeadline := ctx.Deadline()
			require.True(t, hasDeadline)
			require.Greater(t, time.Until(deadline), 15*time.Second)
			require.Equal(t, "app", app)
			require.Equal(t, "m1", id)
			calls = append(calls, "wait")

			return nil
		},
	}
	ctx = flapsutil.NewContextWithClient(ctx, client)
	cleanup := makeCleanupFunc(ctx, "app", &fly.Machine{ID: "m1"})
	cancel()
	cleanup()

	require.Equal(t, []string{"stop", "wait"}, calls)
	require.Empty(t, stderr.String())
}

func TestEphemeralCleanupReportsStopFailure(t *testing.T) {
	streams, _, _, stderr := iostreams.Test()
	client := &mock.FlapsClient{
		StopFunc: func(context.Context, string, fly.StopMachineInput, string) error {
			return errors.New("connection reset")
		},
	}
	ctx := flapsutil.NewContextWithClient(iostreams.NewContext(t.Context(), streams), client)
	makeCleanupFunc(ctx, "app", &fly.Machine{ID: "m1"})()

	require.Contains(t, stderr.String(), "m1")
	require.Contains(t, stderr.String(), "connection reset")
}
