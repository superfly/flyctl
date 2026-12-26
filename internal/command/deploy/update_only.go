package deploy

import (
	"context"
	"errors"
	"fmt"
	"time"

	fly "github.com/superfly/fly-go"
	machcmd "github.com/superfly/flyctl/internal/command/machine"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/machine"
)

func mayBePersistent(m *fly.Machine) bool {
	if m == nil || m.ID == "" || !m.IsActive() || m.State == fly.MachineStateArchived {
		return false
	}
	cfg := m.GetConfig()

	return cfg == nil || !cfg.AutoDestroy && cfg.Metadata["fly_canary"] != "true"
}

// A selected obsolete group can be the only target. In particular,
// --process-groups can hide every empty group in the new config.
func (md *machineDeployment) planUpdateOnlyRemoval(candidates []string) error {
	md.updateOnlySurvivors = nil
	removing := make(map[string]bool)
	for _, lm := range md.resolveProcessGroupChanges().machinesToRemove {
		// An unreachable Machine can have only incomplete_config. Protect it
		// against removal, but don't rely on it as a survivor.
		if m := lm.Machine(); mayBePersistent(m) {
			removing[m.ID] = true
		}
	}
	if len(removing) == 0 {
		return nil
	}
	for _, id := range candidates {
		if !removing[id] {
			md.updateOnlySurvivors = append(md.updateOnlySurvivors, id)
		}
	}
	if len(md.updateOnlySurvivors) == 0 {
		err := errors.New("--update-only would remove all persistent Fly Launch Machines without creating replacements")
		return flyerr.Expected(flyerr.WithSuggestion(err, "Deploy the new group first with `fly deploy --process-groups NEW_GROUP` and omit `--update-only`. To scale down intentionally, use `fly scale count OLD_GROUP=0` before changing the process groups."))
	}

	return nil
}

type updateOnlyLease struct {
	id, nonce, version string
	until              time.Time
}

// Release the survivor before the normal update phase acquires its own leases.
func (md *machineDeployment) removeWithSurvivor(ctx context.Context, removed []machine.LeasableMachine) (err error) {
	survivor, err := md.leaseUpdateOnlySurvivor(ctx, removed[0].Machine())
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, survivor.release(ctx, md)) }()
	if err := md.machineSet.RemoveMachines(ctx, removed); err != nil {
		return err
	}
	for _, mach := range removed {
		if err := survivor.remove(ctx, md, mach.Machine()); err != nil {
			return err
		}
	}

	return nil
}

// A force delete can wait for the configured shutdown timeout. Allow
// room for the response and never issue DELETE past a confirmed grant.
func removalWindow(m *fly.Machine) time.Duration {
	if cfg := m.GetConfig(); cfg != nil && cfg.StopConfig != nil && cfg.StopConfig.Timeout != nil {
		return min(5*time.Minute, max(time.Minute, cfg.StopConfig.Timeout.Duration))
	}

	return time.Minute
}

func (s *updateOnlyLease) release(ctx context.Context, md *machineDeployment) error {
	cleanup, cancel := context.WithTimeout(fly.WithoutHTTPRetries(context.WithoutCancel(ctx)), 5*time.Second)
	defer cancel()
	if err := md.flapsClient.ReleaseLease(cleanup, md.app.Name, s.id, s.nonce); err != nil {
		return fmt.Errorf("release --update-only lease on Machine %s: %w", s.id, err)
	}

	return nil
}

// Limit the grant by both the reported expiry and the requested duration.
func (s *updateOnlyLease) confirm(start time.Time, ttl int, grant *fly.MachineLease) bool {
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
func (md *machineDeployment) leaseUpdateOnlySurvivor(ctx context.Context, first *fly.Machine) (*updateOnlyLease, error) {
	lookup, cancel := context.WithTimeout(fly.WithoutHTTPRetries(ctx), 2*time.Second)
	defer cancel()
	window := removalWindow(first)
	ttl := int(window.Seconds()) + 30
	var lastErr error
	for _, id := range md.updateOnlySurvivors {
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
		s := &updateOnlyLease{id: id, nonce: grant.Data.Nonce, version: grant.Data.Version}
		m, err := md.flapsClient.Get(lookup, md.app.Name, id)
		if err == nil && lookup.Err() == nil && mayBePersistent(m) && m.Config != nil && m.ID == id &&
			m.HostStatus != fly.HostStatusUnreachable && m.IsFlyAppsPlatform() && !m.IsFlyAppsReleaseCommand() && !m.IsFlyAppsConsole() &&
			blueStopVersion(m) == s.version && s.confirm(start, ttl, grant) && time.Until(s.until) > window+10*time.Second {
			return s, nil
		}
		lastErr = err
		if releaseErr := s.release(ctx, md); releaseErr != nil {
			return nil, errors.Join(ctx.Err(), err, releaseErr)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	err := errors.New("--update-only could not confirm a persistent Fly Launch Machine would remain after removing obsolete groups")
	if lastErr != nil {
		err = fmt.Errorf("%w: %w", err, lastErr)
	}

	return nil, flyerr.WithSuggestion(err, "Check `fly status` and wait for other deploys to finish. To deploy a new group first, use `fly deploy --process-groups NEW_GROUP`.")
}

func (s *updateOnlyLease) remove(ctx context.Context, md *machineDeployment, target *fly.Machine) error {
	// Renew synchronously between deletes. A refresh can reacquire an
	// expired nonce, so it must complete within the previous grant.
	window := removalWindow(target)
	if time.Until(s.until) <= window+10*time.Second {
		ttl := int(window.Seconds()) + 30
		start := time.Now()
		deadline := s.until
		if !start.Before(deadline) {
			return fmt.Errorf("--update-only lease expired on Machine %s", s.id)
		}
		renew, cancel := context.WithTimeout(fly.WithoutHTTPRetries(ctx), min(5*time.Second, time.Until(deadline)))
		grant, err := md.flapsClient.RefreshLease(renew, md.app.Name, s.id, &ttl, s.nonce)
		cancel()
		if err != nil {
			return fmt.Errorf("renew --update-only lease on Machine %s: %w", s.id, err)
		}
		if !time.Now().Before(deadline) || !s.confirm(start, ttl, grant) || time.Until(s.until) <= window+10*time.Second {
			return fmt.Errorf("--update-only lost the lease or version of Machine %s", s.id)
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
