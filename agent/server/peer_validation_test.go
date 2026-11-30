package server

import (
	"context"
	"errors"
	"io"
	"log"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/wg"
)

func TestPeerValidationSchedule(t *testing.T) {
	const minute = time.Minute

	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	failed := errors.New("failed")

	t.Run("a new schedule is due", func(t *testing.T) {
		var s peerValidationSchedule

		require.True(t, s.due(start))
	})

	t.Run("due again after the interval", func(t *testing.T) {
		var s peerValidationSchedule
		s.done(start, nil)

		require.False(t, s.due(start.Add(peerValidationInterval-time.Second)))
		require.True(t, s.due(start.Add(peerValidationInterval)))
	})

	t.Run("a failed validation is retried sooner", func(t *testing.T) {
		var s peerValidationSchedule
		s.done(start, failed)

		require.False(t, s.due(start.Add(peerValidationRetryInterval-time.Second)))
		require.True(t, s.due(start.Add(peerValidationRetryInterval)))
	})

	t.Run("the interval is jittered", func(t *testing.T) {
		s := peerValidationSchedule{jitter: func(d time.Duration) time.Duration { return d + minute }}
		s.done(start, nil)

		require.False(t, s.due(start.Add(peerValidationInterval)))
		require.True(t, s.due(start.Add(peerValidationInterval+minute)))
	})

	// time.Now carries a monotonic reading, and that clock stops while a
	// laptop sleeps. Comparing with it would leave peers that expired over a
	// long sleep in place for the rest of the interval after waking.
	t.Run("keeps wall-clock time, so time asleep counts", func(t *testing.T) {
		now := time.Now()
		require.Contains(t, now.String(), " m=")

		var s peerValidationSchedule
		s.done(now, nil)

		require.NotContains(t, s.checked.String(), " m=")
		require.NotContains(t, s.next.String(), " m=")
		require.False(t, s.due(now.Add(minute)))
		require.True(t, s.due(now.Add(peerValidationInterval)))
	})

	t.Run("a clock set back to before the last validation is due", func(t *testing.T) {
		var s peerValidationSchedule
		s.done(start, nil)

		require.True(t, s.due(start.Add(-time.Hour)))
	})

	t.Run("expediting waits out the minimum gap, then is due", func(t *testing.T) {
		var s peerValidationSchedule
		s.done(start, nil)
		s.expedite()

		require.False(t, s.due(start.Add(peerValidationMinGap-time.Second)))
		require.True(t, s.due(start.Add(peerValidationMinGap)))
	})

	t.Run("expediting never pushes a validation back", func(t *testing.T) {
		var s peerValidationSchedule
		s.done(start, failed)
		s.done(start, failed)
		s.next = start.Add(time.Second)
		s.expedite()

		require.True(t, s.due(start.Add(time.Second)))
	})
}

func TestPeerValidationJitter(t *testing.T) {
	for range 1000 {
		d := jitterTenPercent(peerValidationInterval)
		require.GreaterOrEqual(t, d, peerValidationInterval-peerValidationInterval/10)
		require.LessOrEqual(t, d, peerValidationInterval+peerValidationInterval/10)
	}
}

// A request for a validation must never block its caller, the session that
// just failed a probe, even on a server nothing is listening on.
func TestRequestPeerValidationDoesNotBlock(t *testing.T) {
	s := &server{}
	s.peerValidation.done(time.Now(), nil)

	s.requestPeerValidation()
	s.requestPeerValidation()

	require.True(t, s.peerValidation.due(time.Now().Add(peerValidationMinGap)))
}

// The peer of a tunnel that doesn't answer may be one that web removed, and
// only the agent's own validation finds that out.
func TestFailedProbeAsksForPeerValidation(t *testing.T) {
	newServer := func() *server {
		return &server{
			Options: Options{Logger: log.New(io.Discard, "", 0)},
			// A tunnel with no device behind it fails every lookup.
			tunnels:          map[tunnelKey]*wg.Tunnel{{orgSlug: "acme"}: heldTunnel("interactive-test", "fdaa::a")},
			validatePeersNow: make(chan struct{}, 1),
		}
	}
	woken := func(s *server) bool {
		select {
		case <-s.validatePeersNow:
			return true
		default:
			return false
		}
	}

	t.Run("a held tunnel that fails its probe", func(t *testing.T) {
		s := newServer()
		now := time.Now()
		s.peerValidation.done(now, nil)

		err := s.probeTunnel(t.Context(), "acme", "")

		require.Error(t, err)
		require.NotErrorIs(t, err, agent.ErrTunnelUnavailable)
		require.True(t, woken(s))
		require.True(t, s.peerValidation.due(now.Add(peerValidationMinGap)))
	})

	t.Run("no tunnel to probe", func(t *testing.T) {
		s := newServer()
		now := time.Now()
		s.peerValidation.done(now, nil)

		require.ErrorIs(t, s.probeTunnel(t.Context(), "other-org", ""), agent.ErrTunnelUnavailable)

		require.False(t, woken(s))
		require.False(t, s.peerValidation.due(now.Add(peerValidationMinGap)))
	})
}

// runClean runs the agent's clean loop in the current synctest bubble for d
// and returns when web was asked to validate peers, since the start. Each
// validation gets the next error in errs, or nil once they run out. during
// runs alongside the loop.
func runClean(t *testing.T, tokenMode bool, d time.Duration, errs []error, during func(s *server)) []time.Duration {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	start := time.Now()
	var validations []time.Duration
	s := &server{
		Options:          Options{Logger: log.New(io.Discard, "", 0), TokenMode: tokenMode},
		validatePeersNow: make(chan struct{}, 1),
		pruneInvalidPeers: func(context.Context) error {
			validations = append(validations, time.Since(start))
			// A real validation is a round trip to web.
			time.Sleep(300 * time.Millisecond)
			if len(errs) == 0 {
				return nil
			}
			err := errs[0]
			errs = errs[1:]

			return err
		},
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		s.clean(ctx)
	}()
	if during != nil {
		go during(s)
	}

	time.Sleep(d)
	cancel()
	<-done

	return validations
}

func TestCleanValidatesPeers(t *testing.T) {
	const (
		minute = time.Minute
		// halfTick lets a run end between two ticks.
		halfTick = tunnelCheckInterval / 2
	)

	// clean reads the agent's WireGuard state, which lives in viper.
	viper.Reset()
	t.Cleanup(viper.Reset)

	t.Run("two minutes after the agent starts, then every 30 minutes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			validations := runClean(t, false, 92*minute+halfTick, nil, nil)

			require.Equal(t, []time.Duration{2 * minute, 32 * minute, 62 * minute, 92 * minute}, validations)
		})
	})

	t.Run("retries a failed validation after 6 minutes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			errs := []error{errors.New("web is down")}
			validations := runClean(t, false, 38*minute+halfTick, errs, nil)

			require.Equal(t, []time.Duration{2 * minute, 8 * minute, 38 * minute}, validations)
		})
	})

	t.Run("never in token mode", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			validations := runClean(t, true, 70*minute, nil, func(s *server) {
				time.Sleep(10 * minute)
				s.requestPeerValidation()
			})

			require.Empty(t, validations)
		})
	})

	// A tunnel that fails a probe asks for a validation, in case web removed
	// its peer. The first request is served right away. The ones that follow
	// wait until two minutes after that validation, so a tunnel that keeps
	// failing costs web no more than every agent used to.
	t.Run("right away when asked, at most once every two minutes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			validations := runClean(t, false, 44*minute+halfTick, nil, func(s *server) {
				time.Sleep(10*minute + 30*time.Second)
				s.requestPeerValidation()
				time.Sleep(20 * time.Second)
				s.requestPeerValidation()
				time.Sleep(10 * time.Second)
				s.requestPeerValidation()
			})

			require.Equal(t, []time.Duration{
				2 * minute,
				// asked for at 10:30
				10*minute + 30*time.Second,
				// asked for at 10:50 and 11:00: the first tick two minutes after the last one
				14 * minute,
				// and the schedule carries on from there
				44 * minute,
			}, validations)
		})
	})
}
