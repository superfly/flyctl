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

func TestBackgroundRefreshUsesConfirmedLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		// A retry based on just 12s would run before recovery and miss
		// the remaining time on both the initial and the renewed lease.
		var granted, expires time.Time
		grant := func() *fly.MachineLease {
			granted = time.Now()
			lease := successLease("n1", "v1")
			lease.Data.ExpiresAt = granted.Add(13 * time.Second).Unix()
			expires = time.Unix(lease.Data.ExpiresAt, 0)

			return lease
		}
		var remaining []time.Duration
		client := &mock.FlapsClient{
			AcquireLeaseFunc: func(context.Context, string, string, *int) (*fly.MachineLease, error) {
				return grant(), nil
			},
			RefreshLeaseFunc: func(context.Context, string, string, *int, string) (*fly.MachineLease, error) {
				if time.Since(granted) < 11900*time.Millisecond {
					time.Sleep(100 * time.Millisecond)
					return nil, fmt.Errorf("unavailable")
				}
				remaining = append(remaining, time.Until(expires))
				if len(remaining) == 2 {
					cancel()
				}

				return grant(), nil
			},
		}
		lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
		lm.retryDelay = nil
		require.NoError(t, lm.AcquireLease(ctx, 13*time.Second))
		lm.refreshLeaseUntilCanceled(ctx, 13*time.Second, 4*time.Second)
		require.Len(t, remaining, 2)
		for _, left := range remaining {
			require.Positive(t, left, "time remaining at renewal %v", remaining)
		}
	})
}

func TestBackgroundRefreshSlowSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.Sleep(600 * time.Millisecond)
		var expires time.Time
		var arrivals []time.Time
		client := &mock.FlapsClient{
			RefreshLeaseFunc: func(_ context.Context, _, _ string, _ *int, nonce string) (*fly.MachineLease, error) {
				arrivals = append(arrivals, time.Now())
				lease := successLease(nonce, "v1")
				lease.Data.ExpiresAt = time.Now().Add(2 * time.Second).Unix()
				switch len(arrivals) {
				case 1:
					// The host grants the lease before returning the response.
					expires = time.Unix(lease.Data.ExpiresAt, 0)
					time.Sleep(950 * time.Millisecond)
				case 3:
					cancel()
				}

				return lease, nil
			},
		}
		lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
		lm.leaseNonce = "n1"
		lm.retryDelay = nil
		lm.refreshLeaseUntilCanceled(ctx, 2*time.Second, time.Second/3)
		require.Len(t, arrivals, 3)
		require.True(t, arrivals[1].Before(expires), "arrivals %v, expiry %v", arrivals, expires)
		require.InDelta(t, 1.0/3, arrivals[2].Sub(arrivals[1]).Seconds(), 0.021)
	})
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
	for _, setup := range []time.Duration{11 * time.Second, 13 * time.Second, 14 * time.Second} {
		t.Run(setup.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				const ttl = 13 * time.Second
				var attempts []time.Duration
				var start time.Time
				client := &mock.FlapsClient{
					AcquireLeaseFunc: func(context.Context, string, string, *int) (*fly.MachineLease, error) {
						lease := successLease("n1", "v1")
						lease.Data.ExpiresAt = time.Now().Add(ttl).Unix()

						return lease, nil
					},
					RefreshLeaseFunc: func(_ context.Context, _, _ string, _ *int, nonce string) (*fly.MachineLease, error) {
						require.Equal(t, "n1", nonce)
						attempts = append(attempts, time.Since(start))
						if setup < ttl {
							cancel()
							return successLease(nonce, "v1"), nil
						}
						// Another owner can take over after expiry. Back off normally.
						if len(attempts) == 3 {
							cancel()
						}

						return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusConflict, OriginalError: fmt.Errorf("lease currently held")}
					},
				}
				lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
				lm.retryDelay = nil
				require.NoError(t, lm.AcquireLease(ctx, ttl))
				time.Sleep(setup) // The rest of the batch consumes the first interval.
				start = time.Now()
				lm.refreshLeaseUntilCanceled(ctx, ttl, 4*time.Second)
				if setup < ttl {
					require.Equal(t, []time.Duration{0}, attempts)
				} else {
					require.Equal(t, []time.Duration{0, 250 * time.Millisecond, 750 * time.Millisecond}, attempts)
				}
			})
		})
	}
}
