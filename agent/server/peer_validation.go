package server

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/superfly/flyctl/internal/wireguard"
)

const (
	// tunnelCheckInterval is how often the agent closes tunnels whose peer is
	// gone from its WireGuard state. That check is local.
	tunnelCheckInterval = 2 * time.Minute

	// peerValidationInterval is how often the agent asks web which of its
	// peers still exist (validateWireGuardPeers). The call does two things:
	// web extends the expiry of the peers it is asked about, and the agent
	// drops the ones web no longer knows.
	//
	// Neither needs the call often. Web extends a peer once half of its
	// lifetime is left, and an agent's peers live four days
	// (INTERACTIVE_EXPIRY_TIME in web's WireGuardPeer), so one call every two
	// days keeps them alive. A peer that web removed is found sooner than the
	// next scheduled call, when a probe of its tunnel fails; see
	// requestPeerValidation.
	//
	// The agent used to call every two minutes, which dates from a 30-minute
	// peer lifetime. From every running agent that made this web's
	// second-busiest GraphQL operation (superfly/web#5226). Keep the interval
	// well under half of web's peer lifetime.
	peerValidationInterval = 30 * time.Minute

	// peerValidationRetryInterval is how soon a failed validation is tried
	// again.
	peerValidationRetryInterval = 6 * time.Minute

	// peerValidationMinGap is the least time between two validations, however
	// many are asked for. It is what the interval used to be, so a tunnel that
	// keeps failing its probes costs web no more than it did before.
	peerValidationMinGap = tunnelCheckInterval
)

// peerValidationSchedule decides when the agent next validates its peers. The
// zero value is due right away and has no jitter.
//
// It keeps wall-clock times, with the monotonic reading stripped: that clock
// stops while a laptop sleeps, and a long sleep is when peers expire.
type peerValidationSchedule struct {
	mu      sync.Mutex
	checked time.Time
	next    time.Time
	jitter  func(time.Duration) time.Duration
}

// due reports whether to validate now: the interval has passed, or the clock
// was set back to before the last validation.
func (s *peerValidationSchedule) due(now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	now = now.Round(0)

	return !now.Before(s.next) || now.Before(s.checked)
}

// done records a validation that started at now. A failed one is retried
// sooner.
func (s *peerValidationSchedule) done(now time.Time, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	delay := peerValidationRetryInterval
	if err == nil {
		delay = peerValidationInterval
		if s.jitter != nil {
			delay = s.jitter(delay)
		}
	}
	s.checked = now.Round(0)
	s.next = s.checked.Add(delay)
}

// expedite brings the next validation forward, to no sooner than
// peerValidationMinGap after the last one.
func (s *peerValidationSchedule) expedite() {
	s.mu.Lock()
	defer s.mu.Unlock()

	if soonest := s.checked.Add(peerValidationMinGap); soonest.Before(s.next) {
		s.next = soonest
	}
}

// jitterTenPercent returns d moved by up to 10% either way, so agents started
// together don't keep validating together.
func jitterTenPercent(d time.Duration) time.Duration {
	return d - d/10 + rand.N(d/5+1)
}

// requestPeerValidation asks for a validation ahead of schedule, because a
// tunnel isn't working and its peer may be one that web removed. Only the
// agent's own validation can find that out: a command that validates the same
// peers writes the result to the config file, which the agent doesn't read
// again.
func (s *server) requestPeerValidation() {
	s.peerValidation.expedite()

	select {
	case s.validatePeersNow <- struct{}{}:
	default:
		// clean is already due to wake, or nothing is listening (tests).
	}
}

// validatePeers asks web which of the agent's peers still exist and drops the
// rest from its WireGuard state.
func (s *server) validatePeers(ctx context.Context) error {
	if s.pruneInvalidPeers != nil {
		return s.pruneInvalidPeers(ctx)
	}

	return wireguard.PruneInvalidPeers(ctx, s.GetClient(ctx))
}
