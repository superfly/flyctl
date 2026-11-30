package server

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/superfly/flyctl/internal/wireguard"
)

const (
	// tunnelCheckInterval is how often clean closes tunnels whose peer is
	// gone from the agent's state.
	tunnelCheckInterval = 2 * time.Minute

	// peerValidationInterval is how often the agent asks web to validate its
	// peers. Web extends a peer's expiry on that call once half of its
	// lifetime is left, so keep this well under half of that lifetime.
	peerValidationInterval = 30 * time.Minute

	peerValidationRetryInterval = 6 * time.Minute

	// peerValidationMinGap is the least time between two validations.
	peerValidationMinGap = tunnelCheckInterval
)

// peerValidationSchedule decides when the agent next validates its peers. It
// keeps wall-clock time: the monotonic clock stops while a laptop sleeps.
type peerValidationSchedule struct {
	mu        sync.Mutex
	checked   time.Time
	next      time.Time
	requested time.Time
	jitter    func(time.Duration) time.Duration
}

func (s *peerValidationSchedule) due(now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	now = now.Round(0)

	return !now.Before(s.next) || now.Before(s.checked)
}

// done records a validation that started at now.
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
	// a request made while this validation ran still stands
	if s.requested.After(s.checked) {
		s.bringForward()
	}
}

// expedite brings the next validation forward, to no sooner than
// peerValidationMinGap after the last one.
func (s *peerValidationSchedule) expedite(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.requested = now.Round(0)
	s.bringForward()
}

func (s *peerValidationSchedule) bringForward() {
	if soonest := s.checked.Add(peerValidationMinGap); soonest.Before(s.next) {
		s.next = soonest
	}
}

func jitterTenPercent(d time.Duration) time.Duration {
	return d - d/10 + rand.N(d/5+1)
}

// requestPeerValidation asks for a validation ahead of schedule.
func (s *server) requestPeerValidation() {
	s.peerValidation.expedite(time.Now())

	select {
	case s.validatePeersNow <- struct{}{}:
	default:
	}
}

func (s *server) validatePeers(ctx context.Context) error {
	if s.pruneInvalidPeers != nil {
		return s.pruneInvalidPeers(ctx)
	}

	_, err := wireguard.PruneInvalidPeers(ctx, s.GetClient(ctx))

	return err
}
