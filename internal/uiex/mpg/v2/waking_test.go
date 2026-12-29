package v2_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/mock"
	mpgv2 "github.com/superfly/flyctl/internal/uiex/mpg/v2"
)

// waiting returns a context in which GetAwakeClusterById waits as given.
func waiting(timeout, interval time.Duration) context.Context {
	return mpgv2.WithWakeWait(context.Background(), mpgv2.WakeWait{Timeout: timeout, Interval: interval})
}

// clusterWithStatuses answers each lookup with the next credentials status,
// repeating the last one.
func clusterWithStatuses(calls *int, statuses ...string) *mock.MpgV2Client {
	return &mock.MpgV2Client{
		GetClusterByIdFunc: func(context.Context, string) (mpgv2.GetClusterResponse, error) {
			status := statuses[min(*calls, len(statuses)-1)]
			*calls++

			return mpgv2.GetClusterResponse{
				Credentials: mpgv2.GetClusterCredentialsResponse{Status: status},
			}, nil
		},
	}
}

func TestGetAwakeClusterById(t *testing.T) {
	t.Run("returns at once when the cluster is up", func(t *testing.T) {
		var calls int
		var out bytes.Buffer

		response, err := mpgv2.GetAwakeClusterById(context.Background(), clusterWithStatuses(&calls, "ok"), "abc", &out)

		require.NoError(t, err)
		require.Equal(t, "ok", response.Credentials.Status)
		require.Equal(t, 1, calls)
		require.Empty(t, out.String())
	})

	t.Run("waits for a waking cluster and says so once", func(t *testing.T) {
		var calls int
		var out bytes.Buffer

		response, err := mpgv2.GetAwakeClusterById(waiting(time.Minute, time.Millisecond), clusterWithStatuses(&calls, "waking", "waking", "ok"), "abc", &out)

		require.NoError(t, err)
		require.Equal(t, "ok", response.Credentials.Status)
		require.Equal(t, 3, calls)
		require.Equal(t, "Cluster abc is paused and waking up, waiting for it...\n", out.String())
	})

	t.Run("gives up on a cluster that keeps waking", func(t *testing.T) {
		var calls int
		var out bytes.Buffer

		_, err := mpgv2.GetAwakeClusterById(waiting(20*time.Millisecond, 5*time.Millisecond), clusterWithStatuses(&calls, "waking"), "abc", &out)

		require.ErrorIs(t, err, mpgv2.ErrClusterWaking)
		require.Greater(t, calls, 1)
	})

	// The wait ends on a lookup at its timeout, not an interval short of it.
	t.Run("looks once more when the timeout cuts an interval short", func(t *testing.T) {
		var calls int
		var out bytes.Buffer

		_, err := mpgv2.GetAwakeClusterById(waiting(15*time.Millisecond, time.Hour), clusterWithStatuses(&calls, "waking"), "abc", &out)

		require.ErrorIs(t, err, mpgv2.ErrClusterWaking)
		require.Equal(t, 2, calls)
	})

	t.Run("doesn't wait for a paused cluster", func(t *testing.T) {
		var calls int
		var out bytes.Buffer

		_, err := mpgv2.GetAwakeClusterById(context.Background(), clusterWithStatuses(&calls, "paused"), "abc", &out)

		require.ErrorIs(t, err, mpgv2.ErrClusterPaused)
		require.Equal(t, 1, calls)
		require.Empty(t, out.String())
	})

	t.Run("stops when the context ends", func(t *testing.T) {
		ctx, cancel := context.WithCancel(waiting(time.Hour, time.Minute))
		cancel()
		var calls int
		var out bytes.Buffer

		_, err := mpgv2.GetAwakeClusterById(ctx, clusterWithStatuses(&calls, "waking"), "abc", &out)

		require.ErrorIs(t, err, context.Canceled)
	})
}
