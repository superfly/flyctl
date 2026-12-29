package deploy

import (
	"context"
	"errors"
	"fmt"
	"time"

	fly "github.com/superfly/fly-go"
	machcmd "github.com/superfly/flyctl/internal/command/machine"
)

const stagedGroupKey = "fly_flyctl_staged_for"

// An interrupted launch does not count as a persistent survivor.
func stagedOriginal(m *fly.Machine) string {
	if m != nil && m.Cordoned {
		return m.GetMetadataByKey(stagedGroupKey)
	}

	return ""
}

type removalLease struct {
	id, nonce, version string
	until              time.Time
}

// A force delete can wait for the configured shutdown timeout. Allow
// room for the response and never issue DELETE past a confirmed grant.
func removalWindow(m *fly.Machine) time.Duration {
	if cfg := m.GetConfig(); cfg != nil && cfg.StopConfig != nil && cfg.StopConfig.Timeout != nil {
		return min(5*time.Minute, max(time.Minute, cfg.StopConfig.Timeout.Duration))
	}

	return time.Minute
}

func (s *removalLease) release(ctx context.Context, md *machineDeployment) error {
	cleanup, cancel := context.WithTimeout(fly.WithoutHTTPRetries(context.WithoutCancel(ctx)), 5*time.Second)
	defer cancel()
	if err := md.flapsClient.ReleaseLease(cleanup, md.app.Name, s.id, s.nonce); err != nil {
		return fmt.Errorf("release survivor lease on Machine %s: %w", s.id, err)
	}

	return nil
}

// Limit the grant by both the reported expiry and the requested duration.
func (s *removalLease) confirm(start time.Time, ttl int, grant *fly.MachineLease) bool {
	if grant == nil || grant.Status != "success" || grant.Data == nil || grant.Data.Nonce != s.nonce ||
		s.version == "" || grant.Data.Version != s.version {
		return false
	}
	now := time.Now()
	remaining := min(time.Unix(grant.Data.ExpiresAt, 0).Sub(now), launchLeaseDeadline(start, ttl).Sub(now))
	s.until = now.Add(remaining - time.Second)

	return true
}

// A release command or canary can take a long time. Acquire one fresh
// grant before reading the survivor, including a stopped or filtered one.
func (md *machineDeployment) leaseRemovalSurvivor(ctx context.Context, first *fly.Machine, candidates []string, eligible func(*fly.Machine) (bool, error)) (*removalLease, error) {
	lookup, cancel := context.WithTimeout(fly.WithoutHTTPRetries(ctx), 2*time.Second)
	defer cancel()
	window := removalWindow(first)
	ttl := int(window.Seconds()) + 30
	var lastErr error
	for _, id := range candidates {
		if lookup.Err() != nil {
			break
		}
		start := time.Now()
		// Like groupLease, use an empty nonce to acquire a free grant.
		// AcquireLease would retry one busy Machine for the whole budget.
		grant, err := md.flapsClient.RefreshLease(lookup, md.app.Name, id, &ttl, "")
		if err != nil || grant == nil || grant.Status != "success" || grant.Data == nil || grant.Data.Nonce == "" {
			lastErr = err
			continue
		}
		s := &removalLease{id: id, nonce: grant.Data.Nonce, version: grant.Data.Version}
		m, err := md.flapsClient.Get(lookup, md.app.Name, id)
		var validationErr error
		if err == nil && lookup.Err() == nil && m != nil && m.Config != nil && m.ID == id &&
			m.HostStatus == fly.HostStatusOk && blueStopVersion(m) == s.version &&
			s.confirm(start, ttl, grant) && time.Until(s.until) > window+10*time.Second {
			var ok bool
			ok, validationErr = eligible(m)
			if ok && validationErr == nil {
				return s, nil
			}
		}
		lastErr = err
		if releaseErr := s.release(ctx, md); releaseErr != nil || validationErr != nil {
			return nil, errors.Join(ctx.Err(), err, validationErr, releaseErr)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return nil, lastErr
}

func (s *removalLease) remove(ctx context.Context, md *machineDeployment, target *fly.Machine) error {
	// Renew synchronously between deletes. A refresh can reacquire an
	// expired nonce, so it must complete within the previous grant.
	window := removalWindow(target)
	if time.Until(s.until) <= window+10*time.Second {
		ttl := int(window.Seconds()) + 30
		start := time.Now()
		deadline := s.until
		if !start.Before(deadline) {
			return fmt.Errorf("survivor lease expired on Machine %s", s.id)
		}
		renew, cancel := context.WithTimeout(fly.WithoutHTTPRetries(ctx), min(5*time.Second, time.Until(deadline)))
		grant, err := md.flapsClient.RefreshLease(renew, md.app.Name, s.id, &ttl, s.nonce)
		cancel()
		if err != nil {
			return fmt.Errorf("renew survivor lease on Machine %s: %w", s.id, err)
		}
		if !time.Now().Before(deadline) || !s.confirm(start, ttl, grant) || time.Until(s.until) <= window+10*time.Second {
			return fmt.Errorf("lost the survivor lease or version of Machine %s", s.id)
		}
	}
	remove, cancel := context.WithDeadline(ctx, s.until)
	defer cancel()
	if err := remove.Err(); err != nil {
		return err
	}

	if err := machcmd.Destroy(remove, md.app.Name, target, true); err != nil {
		return err
	}

	return remove.Err()
}
