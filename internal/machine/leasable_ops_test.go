package machine

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/statuslogger"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/iostreams"
)

// The operations below must refuse to act on a Machine that this wrapper
// already destroyed, without calling the API.
func TestLeasableMachineRefusesOperationsAfterDestroy(t *testing.T) {
	client := &mock.FlapsClient{
		DestroyFunc: func(context.Context, string, fly.RemoveMachineInput, string) error { return nil },
	}
	lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
	lm.leaseNonce = "nonce"
	require.NoError(t, lm.Destroy(t.Context(), false))

	assert.ErrorContains(t, lm.Update(t.Context(), fly.LaunchMachineInput{}), "already destroyed")
	assert.ErrorContains(t, lm.Stop(t.Context(), "SIGTERM"), "already destroyed")
	assert.ErrorContains(t, lm.Cordon(t.Context()), "already destroyed")
	assert.ErrorContains(t, lm.Start(t.Context()), "already destroyed")

	// A second Destroy is a no-op rather than a second API call (DestroyFunc
	// would still succeed, so swap it for one that fails the test).
	client.DestroyFunc = func(context.Context, string, fly.RemoveMachineInput, string) error {
		t.Fatal("Destroy called twice")
		return nil
	}
	assert.NoError(t, lm.Destroy(t.Context(), true))
	// ReleaseLease after destroy drops the nonce without calling the API.
	assert.NoError(t, lm.ReleaseLease(t.Context()))
	assert.False(t, lm.HasLease())
}

func TestLeasableMachineDestroyErrorKeepsMachineUsable(t *testing.T) {
	boom := errors.New("boom")
	client := &mock.FlapsClient{
		DestroyFunc: func(_ context.Context, app string, in fly.RemoveMachineInput, nonce string) error {
			assert.Equal(t, "test-app", app)
			assert.Equal(t, fly.RemoveMachineInput{ID: "m1", Kill: true}, in)
			assert.Equal(t, "nonce", nonce)
			return boom
		},
		CordonFunc: func(_ context.Context, _ string, id, nonce string) error {
			assert.Equal(t, "m1", id)
			assert.Equal(t, "nonce", nonce)
			return nil
		},
	}
	lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
	lm.leaseNonce = "nonce"

	require.ErrorIs(t, lm.Destroy(t.Context(), true), boom)
	assert.False(t, lm.IsDestroyed())
	assert.NoError(t, lm.Cordon(t.Context()))
}

func TestLeasableMachineUpdate(t *testing.T) {
	t.Run("requires a lease", func(t *testing.T) {
		lm := newTestLeasableMachine(&mock.FlapsClient{}, &fly.Machine{ID: "m1"})
		assert.ErrorContains(t, lm.Update(t.Context(), fly.LaunchMachineInput{}), "no current lease for machine m1")
	})

	t.Run("sends the machine ID and nonce and keeps the response", func(t *testing.T) {
		client := &mock.FlapsClient{
			UpdateFunc: func(_ context.Context, app string, in fly.LaunchMachineInput, nonce string) (*fly.Machine, error) {
				assert.Equal(t, "test-app", app)
				assert.Equal(t, "m1", in.ID, "Update must target the wrapped machine whatever the input says")
				assert.Equal(t, "nonce", nonce)
				return &fly.Machine{ID: "m1", Version: "v2"}, nil
			},
		}
		lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1", Version: "v1"})
		lm.leaseNonce = "nonce"
		require.NoError(t, lm.Update(t.Context(), fly.LaunchMachineInput{ID: "other"}))
		assert.Equal(t, "v2", lm.Machine().Version)
	})

	t.Run("keeps the old machine on error", func(t *testing.T) {
		boom := errors.New("boom")
		client := &mock.FlapsClient{
			UpdateFunc: func(context.Context, string, fly.LaunchMachineInput, string) (*fly.Machine, error) {
				return nil, boom
			},
		}
		lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1", Version: "v1"})
		lm.leaseNonce = "nonce"
		require.ErrorIs(t, lm.Update(t.Context(), fly.LaunchMachineInput{}), boom)
		assert.Equal(t, "v1", lm.Machine().Version)
	})
}

func TestLeasableMachineStop(t *testing.T) {
	client := &mock.FlapsClient{
		StopFunc: func(_ context.Context, app string, in fly.StopMachineInput, nonce string) error {
			assert.Equal(t, "test-app", app)
			assert.Equal(t, fly.StopMachineInput{ID: "m1", Signal: "SIGINT"}, in)
			assert.Equal(t, "nonce", nonce)
			return nil
		},
	}
	lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
	lm.leaseNonce = "nonce"
	assert.NoError(t, lm.Stop(t.Context(), "SIGINT"))
}

func TestLeasableMachineStart(t *testing.T) {
	t.Run("refuses while holding a lease", func(t *testing.T) {
		lm := newTestLeasableMachine(&mock.FlapsClient{}, &fly.Machine{ID: "m1"})
		lm.leaseNonce = "nonce"
		assert.ErrorContains(t, lm.Start(t.Context()), "because it has a lease")
	})

	t.Run("starts without a nonce and returns API errors", func(t *testing.T) {
		boom := errors.New("boom")
		calls := 0
		client := &mock.FlapsClient{
			StartFunc: func(_ context.Context, app, id, nonce string) (*fly.MachineStartResponse, error) {
				calls++
				assert.Equal(t, "test-app", app)
				assert.Equal(t, "m1", id)
				assert.Empty(t, nonce)
				if calls == 1 {
					return &fly.MachineStartResponse{}, nil
				}

				return nil, boom
			},
		}
		lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
		lm.showLogs = true
		ctx, done := statuslogger.SingleLine(iostreams.NewContext(t.Context(), lm.io), false)
		defer done(true)
		assert.NoError(t, lm.Start(ctx))
		assert.ErrorIs(t, lm.Start(ctx), boom)
	})
}

func TestLeasableMachineAcquireLease(t *testing.T) {
	t.Run("already held is a no-op", func(t *testing.T) {
		lm := newTestLeasableMachine(&mock.FlapsClient{}, &fly.Machine{ID: "m1"})
		lm.leaseNonce = "held"
		require.NoError(t, lm.AcquireLease(t.Context(), time.Minute))
		assert.Equal(t, "held", lm.leaseNonce)
	})

	for _, tc := range []struct {
		name    string
		lease   *fly.MachineLease
		err     error
		wantErr string
		nonce   string
	}{
		{name: "success", lease: &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: "n1"}}, nonce: "n1"},
		{name: "api error", err: errors.New("boom"), wantErr: "boom"},
		{name: "not success", lease: &fly.MachineLease{Status: "error", Code: "lease_held", Message: "held by someone"}, wantErr: "did not acquire lease for machine m1 status: error code: lease_held message: held by someone"},
		{name: "missing data", lease: &fly.MachineLease{Status: "success"}, wantErr: "missing data from lease response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &mock.FlapsClient{
				AcquireLeaseFunc: func(_ context.Context, _ string, id string, ttl *int) (*fly.MachineLease, error) {
					assert.Equal(t, "m1", id)
					require.NotNil(t, ttl)
					assert.Equal(t, 90, *ttl, "the TTL is sent in whole seconds")
					return tc.lease, tc.err
				},
			}
			lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
			err := lm.AcquireLease(t.Context(), 90*time.Second+500*time.Millisecond)
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
				assert.False(t, lm.HasLease(), "a failed acquire must not leave a lease behind")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.nonce, lm.leaseNonce)
		})
	}
}

func TestLeasableMachineRefreshLease(t *testing.T) {
	for _, tc := range []struct {
		name    string
		lease   *fly.MachineLease
		err     error
		wantErr string
	}{
		{name: "same nonce", lease: &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: "n1"}}},
		{name: "api error", err: errors.New("boom"), wantErr: "boom"},
		{name: "not success", lease: &fly.MachineLease{Status: "error"}, wantErr: "did not acquire lease"},
		{name: "missing data", lease: &fly.MachineLease{Status: "success"}, wantErr: "missing data"},
		{name: "new nonce", lease: &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: "n2"}}, wantErr: "unexpectedly received a new nonce"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &mock.FlapsClient{
				RefreshLeaseFunc: func(_ context.Context, _ string, id string, ttl *int, nonce string) (*fly.MachineLease, error) {
					assert.Equal(t, "m1", id)
					assert.Equal(t, "n1", nonce)
					assert.Equal(t, 30, *ttl)
					return tc.lease, tc.err
				},
			}
			lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
			lm.leaseNonce = "n1"
			err := lm.RefreshLease(t.Context(), 30*time.Second)
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, "n1", lm.leaseNonce, "refresh never replaces the held nonce")
		})
	}
}

func TestLeasableMachineReleaseLease(t *testing.T) {
	t.Run("without a lease does nothing", func(t *testing.T) {
		lm := newTestLeasableMachine(&mock.FlapsClient{}, &fly.Machine{ID: "m1"})
		assert.NoError(t, lm.ReleaseLease(t.Context()))
	})

	t.Run("releases the held nonce and forgets it", func(t *testing.T) {
		boom := errors.New("boom")
		client := &mock.FlapsClient{
			ReleaseLeaseFunc: func(_ context.Context, _ string, id, nonce string) error {
				assert.Equal(t, "m1", id)
				assert.Equal(t, "n1", nonce)
				return boom
			},
		}
		lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
		lm.leaseNonce = "n1"
		assert.ErrorIs(t, lm.ReleaseLease(t.Context()), boom)
		assert.False(t, lm.HasLease(), "the nonce is dropped even when the API call fails")
	})

	t.Run("still releases after the caller's context is canceled", func(t *testing.T) {
		client := &mock.FlapsClient{
			ReleaseLeaseFunc: func(ctx context.Context, _ string, _, _ string) error {
				return ctx.Err()
			},
		}
		lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
		lm.leaseNonce = "n1"
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		assert.NoError(t, lm.ReleaseLease(ctx), "release must run on a context that is not already canceled")
	})
}

func setLeaseRefreshGracePeriod(t *testing.T, d time.Duration) {
	t.Helper()
	old := leaseRefreshGracePeriod
	leaseRefreshGracePeriod = d
	t.Cleanup(func() { leaseRefreshGracePeriod = old })
}

// The release tests below use real time: synctest's clock doesn't advance
// while ReleaseLease waits for the mutex.
func TestReleaseLeaseStopsStalledRefresh(t *testing.T) {
	const grace = 50 * time.Millisecond
	for _, tc := range []struct {
		name         string
		destroy      bool
		cancelCaller bool
		grace        time.Duration
		releases     int
	}{
		{name: "live machine", grace: grace, releases: 1},
		// These must not wait for the grace period.
		{name: "destroyed machine", destroy: true, grace: time.Hour},
		{name: "canceled caller", cancelCaller: true, grace: time.Hour, releases: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setLeaseRefreshGracePeriod(t, tc.grace)
			started := make(chan struct{})
			var refreshCanceled atomic.Bool
			releases := 0
			client := &mock.FlapsClient{
				DestroyFunc: func(context.Context, string, fly.RemoveMachineInput, string) error { return nil },
				RefreshLeaseFunc: func(ctx context.Context, _, _ string, _ *int, _ string) (*fly.MachineLease, error) {
					close(started)
					<-ctx.Done()
					refreshCanceled.Store(errors.Is(ctx.Err(), context.Canceled))
					return nil, ctx.Err()
				},
				ReleaseLeaseFunc: func(ctx context.Context, _, _, nonce string) error {
					releases++
					assert.Equal(t, "n1", nonce)
					assert.True(t, refreshCanceled.Load(), "released the lease before the refresh stopped")
					return ctx.Err()
				},
			}
			lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
			lm.leaseNonce = "n1"
			lm.StartBackgroundLeaseRefresh(t.Context(), time.Minute, time.Second)
			<-started
			if tc.destroy {
				require.NoError(t, lm.Destroy(t.Context(), true))
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancelCaller {
				cancel()
			}

			start := time.Now()
			require.NoError(t, lm.ReleaseLease(ctx))
			elapsed := time.Since(start)
			if tc.grace == grace {
				assert.GreaterOrEqual(t, elapsed, grace)
			}
			// Well below the refresh's own timeout.
			assert.Less(t, elapsed, 5*time.Second)
			assert.True(t, refreshCanceled.Load())
			assert.False(t, lm.HasLease())
			assert.Equal(t, tc.releases, releases)
		})
	}
}

// The server may process a canceled refresh after the release and recreate
// the lease, so a refresh that is making progress must finish first.
func TestReleaseLeaseWaitsForHealthyRefresh(t *testing.T) {
	setLeaseRefreshGracePeriod(t, time.Hour)
	started := make(chan struct{})
	var refreshes atomic.Int32
	var refreshed atomic.Bool
	client := &mock.FlapsClient{
		RefreshLeaseFunc: func(ctx context.Context, _, _ string, _ *int, nonce string) (*fly.MachineLease, error) {
			if refreshes.Add(1) == 1 {
				close(started)
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
			refreshed.Store(true)

			return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: nonce}}, nil
		},
		ReleaseLeaseFunc: func(context.Context, string, string, string) error {
			assert.True(t, refreshed.Load(), "the refresh was canceled instead of finishing")
			return nil
		},
	}
	lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
	lm.leaseNonce = "n1"
	lm.StartBackgroundLeaseRefresh(t.Context(), time.Minute, time.Second)
	<-started
	require.NoError(t, lm.ReleaseLease(t.Context()))
	after := refreshes.Load()
	time.Sleep(20 * time.Millisecond)
	assert.Equal(t, after, refreshes.Load(), "refreshing continued after the release")
}

func TestDirectRefreshLeaseUsesCallerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &mock.FlapsClient{
			RefreshLeaseFunc: func(ctx context.Context, _, _ string, _ *int, nonce string) (*fly.MachineLease, error) {
				assert.False(t, tracing.FailuresOnly(ctx), "direct refreshes should always be traced")
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(11 * time.Second):
					return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: nonce}}, nil
				}
			},
		}
		lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
		lm.leaseNonce = "n1"

		// A slow direct refresh must not abort release command setup.
		require.NoError(t, lm.RefreshLease(t.Context(), 13*time.Second))

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		require.ErrorIs(t, lm.RefreshLease(ctx, 13*time.Second), context.DeadlineExceeded)
		assert.True(t, lm.HasLease())
	})
}

func TestReleaseLeaseTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &mock.FlapsClient{
			ReleaseLeaseFunc: func(ctx context.Context, _, _, _ string) error {
				<-ctx.Done()
				return ctx.Err()
			},
		}
		lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
		lm.leaseNonce = "n1"
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()

		start := time.Now()
		require.ErrorIs(t, lm.ReleaseLease(ctx), context.DeadlineExceeded)
		assert.Equal(t, 10*time.Second, time.Since(start))
		assert.NoError(t, ctx.Err())
		assert.False(t, lm.HasLease())
	})
}

// Uses the delays of a deploy: a refresh starts (ttl-1s)/3 after the last one.
func TestBackgroundRefreshKeepsLeaseAlive(t *testing.T) {
	for _, tc := range []struct {
		name string
		ttl  time.Duration
		// Response time of each refresh, repeating the last. Zero never answers.
		responses []time.Duration
	}{
		{name: "slow responses", ttl: 13 * time.Second, responses: []time.Duration{5 * time.Second}},
		{name: "one stalled request", ttl: 13 * time.Second, responses: []time.Duration{0, time.Second}},
		{name: "one stalled request on the shortest lease", ttl: 2 * time.Second, responses: []time.Duration{0, 100 * time.Millisecond}},
		{name: "one stalled request on a long lease", ttl: time.Minute, responses: []time.Duration{0, time.Second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls, renewals := 0, 0
				expires := time.Now().Add(tc.ttl)
				client := &mock.FlapsClient{
					RefreshLeaseFunc: func(ctx context.Context, _, _ string, _ *int, nonce string) (*fly.MachineLease, error) {
						response := tc.responses[min(calls, len(tc.responses)-1)]
						calls++
						if response == 0 {
							<-ctx.Done()
							return nil, ctx.Err()
						}
						select {
						case <-ctx.Done():
							return nil, ctx.Err()
						case <-time.After(response):
						}
						assert.True(t, time.Now().Before(expires), "the lease expired before refresh %d finished", calls)
						expires = time.Now().Add(tc.ttl)
						renewals++

						return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: nonce}}, nil
					},
				}
				lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
				lm.retryDelay = nil
				lm.leaseNonce = "n1"
				ctx, cancel := context.WithCancel(t.Context())
				lm.StartBackgroundLeaseRefresh(ctx, tc.ttl, (tc.ttl-time.Second)/3)
				time.Sleep(3 * tc.ttl)
				cancel()
				synctest.Wait()
				assert.GreaterOrEqual(t, renewals, 3)
			})
		})
	}
}

func TestLeasableMachineBackgroundLeaseRefresh(t *testing.T) {
	t.Run("update while a refresh is in flight", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			started := make(chan struct{})
			client := &mock.FlapsClient{
				RefreshLeaseFunc: func(_ context.Context, _, id string, _ *int, nonce string) (*fly.MachineLease, error) {
					assert.Equal(t, "m1", id)
					close(started)
					// Let Update replace the Machine before the response arrives.
					time.Sleep(time.Second)
					cancel()

					return successLease(nonce, "v1"), nil
				},
				UpdateFunc: func(context.Context, string, fly.LaunchMachineInput, string) (*fly.Machine, error) {
					return &fly.Machine{ID: "m1", Version: "v2"}, nil
				},
			}
			lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1", Version: "v1"})
			lm.leaseNonce = "n1"
			lm.StartBackgroundLeaseRefresh(ctx, 13*time.Second, 4*time.Second)
			<-started
			require.NoError(t, lm.Update(ctx, fly.LaunchMachineInput{}))
			require.NoError(t, ctx.Err(), "update waited for the refresh")
			<-ctx.Done()
			synctest.Wait()
			require.Equal(t, "v2", lm.Machine().Version)
		})
	})

	t.Run("only a successful destroy cancels an in-flight refresh", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			started := make(chan context.Context)
			destroyErr := errors.New("destroy failed")
			client := &mock.FlapsClient{
				DestroyFunc: func(context.Context, string, fly.RemoveMachineInput, string) error {
					return destroyErr
				},
				RefreshLeaseFunc: func(ctx context.Context, _, _ string, _ *int, _ string) (*fly.MachineLease, error) {
					started <- ctx
					<-ctx.Done()
					return nil, ctx.Err()
				},
			}
			lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
			lm.leaseNonce = "n1"
			lm.StartBackgroundLeaseRefresh(ctx, time.Minute, time.Second)
			refresh := <-started

			require.ErrorIs(t, lm.Destroy(ctx, true), destroyErr)
			require.NoError(t, refresh.Err())
			destroyErr = nil
			require.NoError(t, lm.Destroy(ctx, true))
			require.ErrorIs(t, refresh.Err(), context.Canceled)
			require.NoError(t, lm.ReleaseLease(ctx))
			require.False(t, lm.HasLease())
			require.NoError(t, ctx.Err())
		})
	})

	t.Run("destroy during an in-flight refresh stops the next refresh", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := make(chan struct{})
			finished := make(chan struct{})
			var refreshes int
			client := &mock.FlapsClient{
				DestroyFunc: func(context.Context, string, fly.RemoveMachineInput, string) error { return nil },
				RefreshLeaseFunc: func(_ context.Context, _, _ string, _ *int, nonce string) (*fly.MachineLease, error) {
					refreshes++
					if refreshes == 1 {
						close(started)
						// Fake time keeps the request in flight without synchronizing
						// the next destroyed-state read with the write in Destroy.
						time.Sleep(time.Second)
						close(finished)
					}

					return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: nonce}}, nil
				},
			}
			lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
			lm.leaseNonce = "n1"
			lm.StartBackgroundLeaseRefresh(t.Context(), time.Minute, time.Second)

			<-started
			require.NoError(t, lm.Destroy(t.Context(), true))
			select {
			case <-finished:
				t.Fatal("destroy waited for the refresh to finish")
			default:
			}

			<-finished
			// The test helper schedules a refresh every millisecond.
			time.Sleep(2 * time.Millisecond)
			synctest.Wait()
			require.Equal(t, 1, refreshes)
		})
	})

	t.Run("refreshes until the lease is released", func(t *testing.T) {
		var refreshes atomic.Int32
		released := make(chan struct{})
		client := &mock.FlapsClient{
			RefreshLeaseFunc: func(ctx context.Context, _ string, _ string, _ *int, nonce string) (*fly.MachineLease, error) {
				assert.True(t, tracing.FailuresOnly(ctx), "only failed background refreshes should be traced")
				refreshes.Add(1)
				if err := ctx.Err(); err != nil {
					return nil, err
				}

				return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: nonce}}, nil
			},
			ReleaseLeaseFunc: func(context.Context, string, string, string) error {
				close(released)
				return nil
			},
		}
		lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
		lm.leaseNonce = "n1"
		lm.StartBackgroundLeaseRefresh(t.Context(), time.Minute, time.Millisecond)
		require.Eventually(t, func() bool { return refreshes.Load() >= 2 }, 2*time.Second, time.Millisecond)

		require.NoError(t, lm.ReleaseLease(t.Context()))
		<-released
		// Let any in-flight refresh observe the cancellation, then check that refreshing stopped.
		time.Sleep(20 * time.Millisecond)
		after := refreshes.Load()
		time.Sleep(20 * time.Millisecond)
		assert.LessOrEqual(t, refreshes.Load(), after+1, "refresh loop kept running after release")
	})

	t.Run("stops when the machine is gone", func(t *testing.T) {
		var refreshes atomic.Int32
		client := &mock.FlapsClient{
			RefreshLeaseFunc: func(context.Context, string, string, *int, string) (*fly.MachineLease, error) {
				refreshes.Add(1)
				return nil, errors.New("machine not found")
			},
		}
		lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
		lm.leaseNonce = "n1"
		lm.StartBackgroundLeaseRefresh(t.Context(), time.Minute, time.Millisecond)
		require.Eventually(t, func() bool { return refreshes.Load() == 1 }, 2*time.Second, time.Millisecond)
		time.Sleep(30 * time.Millisecond)
		assert.Equal(t, int32(1), refreshes.Load())
		lm.leaseRefreshCancelFunc()
	})
}

func TestGetMinIntervalAndMinGracePeriod(t *testing.T) {
	d := func(v time.Duration) *fly.Duration { return &fly.Duration{Duration: v} }
	lm := newTestLeasableMachine(&mock.FlapsClient{}, &fly.Machine{ID: "m1", Config: &fly.MachineConfig{
		Checks: map[string]fly.MachineCheck{
			"a": {Interval: d(30 * time.Second), GracePeriod: d(5 * time.Second)},
		},
		Services: []fly.MachineService{{
			Checks: []fly.MachineServiceCheck{{Interval: d(10 * time.Second), GracePeriod: d(500 * time.Millisecond)}},
		}},
	}})
	interval, grace := lm.GetMinIntervalAndMinGracePeriod()
	assert.Equal(t, 10*time.Second, interval)
	assert.Equal(t, 500*time.Millisecond, grace)

	lm = newTestLeasableMachine(&mock.FlapsClient{}, &fly.Machine{ID: "m1", Config: &fly.MachineConfig{}})
	interval, grace = lm.GetMinIntervalAndMinGracePeriod()
	assert.Equal(t, 60*time.Second, interval, "default when no checks are configured")
	assert.Equal(t, time.Second, grace)
}

func TestLeaseRefreshStopsAtOwnerDeadline(t *testing.T) {
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	done := make(chan struct{})
	go func() {
		var lm leasableMachine
		lm.refreshLeaseUntilCanceled(ctx, time.Hour, time.Minute)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("lease refresher outlived the owner deadline")
	}
}
