package machine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/mock"
)

func TestLeaseRefreshHTTPRetries(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"status":"success","data":{"nonce":"n1"}}`)
	}))
	defer server.Close()
	t.Setenv("FLY_FLAPS_BASE_URL", server.URL)
	client, err := flaps.NewWithOptions(t.Context(), flaps.NewClientOpts{Tokens: tokens.Parse("")})
	require.NoError(t, err)
	lm := newTestLeasableMachine(nil, &fly.Machine{ID: "m1"})
	lm.flapsClient = client
	lm.leaseNonce = "n1"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Run two iterations without sleeping and record the scheduled delays.
	var delays []time.Duration
	lm.retryDelay = func(d time.Duration) time.Duration {
		delays = append(delays, d)
		if len(delays) == 3 {
			cancel()
			return time.Hour
		}

		return 0
	}
	lm.refreshLeaseUntilCanceled(ctx, 13*time.Second, 4*time.Second)
	require.Equal(t, int32(2), attempts.Load())
	require.Equal(t, 250*time.Millisecond, delays[1])
	require.Greater(t, delays[2], 3*time.Second)

	// Direct callers still recover within a single RefreshLease call.
	attempts.Store(0)
	require.NoError(t, lm.RefreshLease(t.Context(), 13*time.Second))
	require.Equal(t, int32(2), attempts.Load())
}

func TestBackgroundRefreshBeforeLeaseExpiry(t *testing.T) {
	// Deploy can request a longer TTL on the first renewal after launch.
	for _, duration := range []time.Duration{13 * time.Second, time.Minute} {
		t.Run(duration.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				// A 13s lease issued at .900 expires 12.1s later in whole Unix seconds.
				time.Sleep(900 * time.Millisecond)
				start := time.Now()
				expiry := start.Add(13 * time.Second).Truncate(time.Second)
				var renewed time.Time
				client := &mock.FlapsClient{
					RefreshLeaseFunc: func(_ context.Context, _, _ string, _ *int, nonce string) (*fly.MachineLease, error) {
						if time.Since(start) < 8353*time.Millisecond {
							time.Sleep(100 * time.Millisecond)
							return nil, fmt.Errorf("unavailable")
						}
						renewed = time.Now()
						cancel()

						return successLease(nonce, "v1"), nil
					},
				}
				lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
				lm.leaseNonce = "n1"
				lm.retryDelay = nil
				lm.refreshLeaseUntilCanceled(ctx, duration, 4*time.Second)
				require.False(t, renewed.IsZero())
				require.True(t, renewed.Before(expiry), "renewed at %v, expired at %v", renewed, expiry)
			})
		})
	}
}

func TestBackgroundRefreshLastRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		renewBy := time.Now().Add(12 * time.Second)
		failedAt := renewBy.Add(-400 * time.Millisecond)
		var attempts []time.Time
		client := &mock.FlapsClient{
			RefreshLeaseFunc: func(context.Context, string, string, *int, string) (*fly.MachineLease, error) {
				attempts = append(attempts, time.Now())
				switch len(attempts) {
				case 5:
					// The next backoff is 4s, but there's still time for one retry.
					time.Sleep(time.Until(failedAt))
				case 7:
					cancel()
				}

				return nil, fmt.Errorf("unavailable")
			},
		}
		lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
		lm.leaseNonce = "n1"
		lm.retryDelay = nil
		lm.refreshLeaseUntilCanceled(ctx, 13*time.Second, 4*time.Second)
		require.Len(t, attempts, 7)
		require.Less(t, attempts[5].Sub(failedAt), 400*time.Millisecond)
		require.GreaterOrEqual(t, attempts[5].Sub(failedAt), 250*time.Millisecond)
		require.Equal(t, 4*time.Second, attempts[6].Sub(attempts[5]))
	})
}

func TestBackgroundRefreshUsesAcquiredExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		expires := time.Now().Add(13 * time.Second)
		var renewed time.Time
		client := &mock.FlapsClient{
			AcquireLeaseFunc: func(context.Context, string, string, *int) (*fly.MachineLease, error) {
				lease := successLease("n1", "v1")
				lease.Data.ExpiresAt = expires.Unix()

				return lease, nil
			},
			RefreshLeaseFunc: func(_ context.Context, _, _ string, _ *int, nonce string) (*fly.MachineLease, error) {
				renewed = time.Now()
				cancel()

				return successLease(nonce, "v1"), nil
			},
		}
		lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
		lm.retryDelay = nil
		require.NoError(t, lm.AcquireLease(ctx, 13*time.Second))
		// The rest of the batch takes longer than the first refresh interval.
		time.Sleep(11 * time.Second)
		lm.refreshLeaseUntilCanceled(ctx, 13*time.Second, 4*time.Second)
		require.False(t, renewed.IsZero())
		require.True(t, renewed.Before(expires))
	})
}
