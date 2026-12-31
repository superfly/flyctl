package deploy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/oklog/ulid/v2"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	machcmd "github.com/superfly/flyctl/internal/command/machine"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/haikunator"
	"github.com/superfly/flyctl/internal/machine"
)

type groupMachine struct {
	machine.LeasableMachine
	clock       *launchLeaseClock
	skipLaunch  bool
	recovered   bool
	stopRefresh context.CancelFunc
}

type leaseInstant struct {
	local  time.Time
	uptime time.Duration
}

// Sample uptime on the outside of both timestamps to include the whole request.
func leaseSent() leaseInstant {
	return leaseInstant{uptime: leaseUptime(), local: time.Now()}
}

func leaseReceived() leaseInstant {
	return leaseInstant{local: time.Now(), uptime: leaseUptime()}
}

func (end leaseInstant) since(start leaseInstant) time.Duration {
	return leaseAge(end.local.Sub(start.local), end.local.Round(0).Sub(start.local), start.uptime, end.uptime)
}

// Pair a host timestamp with the local start of the request that produced it.
type launchLeaseClock struct {
	sent    leaseInstant
	host    time.Time
	initial bool // No background refresh has started yet.
}

type groupLaunch struct {
	*fly.Machine
	clock     *launchLeaseClock // Recovered launches acquire a separate lease.
	expiresAt time.Time
}

// A create can outlive its response. Tag one attempt and never replay the POST.
// A confirmed canary is returned even on failure so the caller can clean it up.
func (md *machineDeployment) launchGroupMachine(ctx context.Context, input fly.LaunchMachineInput) (m *groupLaunch, recovered bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}

	// Cloning copies the config, including its metadata, but not the name.
	if input.Name == "" {
		input.Name = haikunator.Haikunator().Build()
	}
	meta := input.Config.Metadata
	meta[deployUpdateIDMetadataKey] = ulid.Make().String()
	started := leaseSent()
	created, err := md.flapsClient.Launch(fly.WithoutHTTPRetries(ctx), md.app.Name, input)
	canary := meta["fly_canary"] == "true"
	if err == nil {
		m = &groupLaunch{Machine: created, expiresAt: launchLeaseDeadline(started.local, input.LeaseTTL)}
		if created != nil && created.LeaseNonce != "" {
			host, _ := time.Parse(time.RFC3339, created.CreatedAt)
			m.clock = &launchLeaseClock{sent: started, host: host}
			// The grant starts on the host before the launch response is sent.
			// Renew a slow response before relying on its nonce for checks.
			if leaseReceived().since(started) >= (time.Duration(input.LeaseTTL)*time.Second-time.Second)/3 {
				m.clock.initial = true
				m.expiresAt, err = md.renewGroupLease(ctx, created, m.clock)
				if err != nil {
					return m, false, err
				}
			}
		}

		return m, false, ctx.Err()
	}
	// net/http can return the errgroup's cancellation cause. A sibling's
	// rejection says nothing about whether this canary was created.
	if ctx.Err() != nil && errors.Is(err, context.Cause(ctx)) {
		err = ctx.Err()
	}
	if !machineWriteOutcomeUnknown(err) || md.waitTimeout <= 0 || (!canary && !transientGroupError(err)) {
		return nil, false, err
	}

	m, err = md.recoverGroupMachine(ctx, input, err)

	return m, true, err
}

func (md *machineDeployment) recoverGroupMachine(ctx context.Context, input fly.LaunchMachineInput, launchErr error) (*groupLaunch, error) {
	meta := input.Config.Metadata
	tag, canary := meta[deployUpdateIDMetadataKey], meta["fly_canary"] == "true"
	// Only discovery and lease acquisition can outlive a canceled canary.
	// Readiness uses the caller's remaining wait budget, including discovery.
	wait, stopWait := context.WithTimeout(ctx, md.waitTimeout)
	defer stopWait()
	parent := ctx
	if canary {
		// A sibling can fail after the create committed. Finish identifying the
		// canary for cleanup, but never resume a canceled deployment.
		parent = context.WithoutCancel(ctx)
	}
	lookup, cancel := context.WithTimeout(parent, min(md.waitTimeout, time.Minute))
	defer cancel()
	match := func(m *fly.Machine) bool {
		// Older responses have only instance_id. If both are present they must agree.
		return m != nil && m.ID != "" && m.Name == input.Name && m.InstanceID != "" &&
			(m.Version == "" || m.InstanceID == m.Version) &&
			m.GetMetadataByKey(deployUpdateIDMetadataKey) == tag &&
			m.GetMetadataByKey("fly_canary") == meta["fly_canary"] &&
			m.GetMetadataByKey(fly.MachineConfigMetadataKeyFlyReleaseId) == md.releaseId &&
			m.ProcessGroup() == meta[fly.MachineConfigMetadataKeyFlyProcessGroup]
	}
	target := fly.MachineStateStarted
	if input.SkipLaunch {
		target = fly.MachineStateStopped
	}
	found := md.findGroupMachine(lookup, tag, target, canary, match)
	if found == nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("could not confirm Machine %s for launch %s: %w", input.Name, tag, launchErr)
	}

	// Only the original response could prove ownership of the create lease.
	// Wait out that short grant and acquire our own on the same version.
	lease, _, leaseErr := md.groupLease(lookup, found.ID, "")
	if leaseErr != nil {
		return nil, fmt.Errorf("acquire lease on recovered Machine %s: %w", found.ID, leaseErr)
	}
	if lease == nil || lease.Status != "success" || lease.Data == nil || lease.Data.Nonce == "" {
		return nil, fmt.Errorf("missing lease on recovered Machine %s", found.ID)
	}
	owned := *found
	owned.Version, owned.LeaseNonce = found.InstanceID, lease.Data.Nonce
	if lease.Data.Version != owned.Version || lease.Data.ExpiresAt <= time.Now().Unix() {
		lm := machine.NewLeasableMachine(md.flapsClient, md.io, md.app.Name, &owned, false)
		return nil, errors.Join(fmt.Errorf("could not verify lease for recovered Machine %s at version %s", owned.ID, owned.Version), releaseGroupLease(ctx, lm))
	}

	// The Machine could have stopped or changed while the lease was held.
	// Keep cleanup ownership even when the new state fails the deployment.
	result := &groupLaunch{Machine: &owned, expiresAt: time.Unix(lease.Data.ExpiresAt, 0)}
	for wait.Err() == nil {
		deadline := result.expiresAt.Add(-time.Second)
		if time.Until(deadline) <= DefaultLeaseTtl/3 {
			result.expiresAt, leaseErr = md.renewGroupLease(wait, &owned, nil)
			if leaseErr != nil {
				return result, leaseErr
			}
			deadline = result.expiresAt.Add(-time.Second)
		}
		read, stop := context.WithDeadline(wait, deadline)
		fresh, readErr := md.flapsClient.Get(read, md.app.Name, owned.ID)
		stop()
		if readErr == nil {
			if !match(fresh) || fresh.ID != owned.ID || fresh.InstanceID != owned.Version {
				lm := machine.NewLeasableMachine(md.flapsClient, md.io, md.app.Name, &owned, false)
				return nil, errors.Join(fmt.Errorf("Machine %s changed after lease acquisition", owned.ID), releaseGroupLease(ctx, lm))
			}
			if fresh.HostStatus == fly.HostStatusOk && fresh.State == target && wait.Err() == nil && time.Until(deadline) > 0 {
				// A slow Get can leave too little time for the first background refresh.
				if time.Until(deadline) <= DefaultLeaseTtl/3 {
					result.expiresAt, leaseErr = md.renewGroupLease(wait, &owned, nil)
					if leaseErr != nil {
						return result, leaseErr
					}
				}
				ready := *fresh
				ready.Version, ready.LeaseNonce = owned.Version, owned.LeaseNonce
				result.Machine = &ready

				return result, ctx.Err()
			}
			if fresh.HostStatus == fly.HostStatusUnreachable || (fresh.HostStatus != fly.HostStatusUnknown && !launchPending(fresh.State, target)) {
				break
			}
		} else if read.Err() != context.DeadlineExceeded && !retryGroupMachineLookup(readErr) {
			break
		}
		// net/http can report a canceled request when only the read deadline
		// elapsed. Renew before waiting again if the grant is about to expire.
		if time.Until(deadline) <= time.Second {
			continue
		}
		select {
		case <-wait.Done():
		case <-time.After(time.Second):
		}
	}

	if ctx.Err() != nil {
		return result, ctx.Err()
	}

	return result, fmt.Errorf("could not confirm %s Machine %s under lease: %w", target, owned.ID, launchErr)
}

func launchPending(state, target string) bool {
	return state == "pending" || state == fly.MachineStateCreated || (target == fly.MachineStateStarted && state == "starting")
}

func transientGroupError(err error) bool {
	// A permanent 4xx may mention a transport error such as EOF in its body.
	var response *flaps.FlapsError
	if errors.As(err, &response) && response.ResponseStatusCode/100 == 4 {
		return response.ResponseStatusCode == http.StatusRequestTimeout || response.ResponseStatusCode == http.StatusTooManyRequests
	}
	var networkErr net.Error

	return (errors.As(err, &networkErr) && networkErr.Timeout()) || flapsutil.IsTransientFlapsError(err)
}

// A replica can briefly miss a just-created Machine even after List found it.
func retryGroupMachineLookup(err error) bool {
	var response *flaps.FlapsError

	return transientGroupError(err) || (errors.As(err, &response) &&
		response.ResponseStatusCode == http.StatusNotFound && response.Error() == "machine not found")
}

func (md *machineDeployment) findGroupMachine(ctx context.Context, tag, target string, canary bool, match func(*fly.Machine) bool) *fly.Machine {
	query := url.Values{"metadata." + deployUpdateIDMetadataKey: {tag}}.Encode()
	next := time.NewTimer(0)
	defer next.Stop()
	var id, instance string
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-next.C:
		}
		if ctx.Err() != nil {
			return nil
		}
		next.Reset(time.Second)
		machines, err := md.flapsClient.List(ctx, md.app.Name, query)
		if transientGroupError(err) {
			continue
		}
		if err != nil || ctx.Err() != nil || len(machines) > 1 {
			return nil
		}
		if len(machines) == 0 {
			if id != "" {
				return nil
			}
			continue
		}
		m := machines[0]
		if !match(m) || (id != "" && (id != m.ID || instance != m.InstanceID)) {
			return nil
		}
		id, instance = m.ID, m.InstanceID
		fresh, err := md.flapsClient.Get(ctx, md.app.Name, id)
		if retryGroupMachineLookup(err) {
			continue
		}
		if err != nil || ctx.Err() != nil || !match(fresh) || fresh.ID != id || fresh.InstanceID != instance {
			return nil
		}
		// Once identity is known, wait for startup and host health under lease.
		if !canary && (fresh.HostStatus == fly.HostStatusUnreachable ||
			(fresh.State != target && !launchPending(fresh.State, target))) {
			return nil
		}

		return fresh
	}
}

func releaseGroupLease(ctx context.Context, lm machine.LeasableMachine) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := lm.ReleaseLease(fly.WithoutHTTPRetries(cleanup)); err != nil && !isReleaseCommandNotFound(err) {
		return fmt.Errorf("release lease on Machine %s: %w", lm.Machine().ID, err)
	}

	return nil
}

// A lost lease response can leave a live grant. An empty nonce can only
// acquire a free lease, so wait out conflicts without adopting a read nonce.
// Reserve time for a second acquisition and confirmation within the lookup.
func (md *machineDeployment) groupLease(ctx context.Context, id, nonce string) (*fly.MachineLease, leaseInstant, error) {
	if nonce != "" {
		// Direct launches can renew outside the bounded recovery lookup.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
	}
	deadline, _ := ctx.Deadline()
	ttl := int(DefaultLeaseTtl.Seconds())
	for ctx.Err() == nil {
		if nonce == "" {
			ttl = min(ttl, max(2, int(time.Until(deadline)/(3*time.Second))))
		}
		attempt, cancel := context.WithTimeout(ctx, time.Duration(min(5, ttl))*time.Second)
		sent := leaseSent()
		grant, err := md.flapsClient.RefreshLease(fly.WithoutHTTPRetries(attempt), md.app.Name, id, &ttl, nonce)
		cancel()
		conflict := nonce == "" && isReleaseCommandLeaseConflict(err)
		if !conflict && !retryGroupMachineLookup(err) {
			return grant, sent, err
		}
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}

	return nil, leaseInstant{}, ctx.Err()
}

// Refresh only a grant obtained from a successful create or lease request.
// Matching the returned version also catches a change during a slow create.
func (md *machineDeployment) renewGroupLease(ctx context.Context, m *fly.Machine, clock *launchLeaseClock) (time.Time, error) {
	if m.LeaseNonce == "" {
		return time.Time{}, fmt.Errorf("missing lease on Machine %s", m.ID)
	}
	renewing := leaseSent()
	if clock != nil {
		ctx = flapsutil.WithLaunchRenewal(ctx)
	}
	grant, sent, err := md.groupLease(ctx, m.ID, m.LeaseNonce)
	if err != nil {
		return time.Time{}, fmt.Errorf("refresh lease on Machine %s: %w", m.ID, err)
	}
	version := m.Version
	if version == "" {
		version = m.InstanceID
	}
	matches := func(lease *fly.MachineLease) bool {
		return lease != nil && lease.Status == "success" && lease.Data != nil &&
			lease.Data.Nonce == m.LeaseNonce && lease.Data.Version == version
	}
	if version == "" || !matches(grant) {
		return time.Time{}, fmt.Errorf("lease or version changed on Machine %s", m.ID)
	}
	hostExpiry := time.Unix(grant.Data.ExpiresAt, 0)
	expiresAt := hostExpiry
	if clock != nil {
		var verify bool
		expiresAt, verify = clock.deadline(renewing, leaseReceived(), hostExpiry)
		if verify {
			// A long placement can make an expired response indistinguishable
			// from a fresh one. Verify ownership and expiry with the host.
			read, cancel := context.WithDeadline(fly.WithoutHTTPRetries(ctx), expiresAt.Add(-time.Second))
			live, err := md.flapsClient.FindLease(read, md.app.Name, m.ID)
			cancel()
			if err != nil {
				return time.Time{}, fmt.Errorf("verify renewed lease on Machine %s: %w", m.ID, err)
			}
			if !matches(live) || live.Data.ExpiresAt != grant.Data.ExpiresAt {
				return time.Time{}, fmt.Errorf("lease or version changed on Machine %s", m.ID)
			}
			expiresAt, _ = clock.deadline(renewing, leaseReceived(), hostExpiry)
		}
	}
	if time.Until(expiresAt) <= time.Second {
		return time.Time{}, fmt.Errorf("lease expired on Machine %s", m.ID)
	}
	if clock != nil && !clock.host.IsZero() {
		clock.record(sent, hostExpiry)
	}

	return expiresAt, nil
}

// Pair the grant with the attempt that succeeded. A client can sleep
// before the request reaches the host. Keep the tighter upper bound on
// host time when another verified renewal is available before cutover.
func (clock *launchLeaseClock) record(sent leaseInstant, expiry time.Time) {
	granted := expiry.Add(-DefaultLeaseTtl)
	if clock.initial || granted.Sub(clock.host) < sent.since(clock.sent) {
		*clock = launchLeaseClock{sent: sent, host: granted}
	}
}

// A wall-clock correction before or during renewal must not age a new grant.
// Go's monotonic clock can pause during sleep. Use a counter that includes
// sleep when available, falling back to the longer local interval.
func leaseAge(monotonic, wall, startUptime, endUptime time.Duration) time.Duration {
	if startUptime > 0 && endUptime >= startUptime {
		return max(monotonic, endUptime-startUptime)
	}

	return max(monotonic, wall)
}

func (clock launchLeaseClock) deadline(renewing, received leaseInstant, expiry time.Time) (deadline time.Time, verify bool) {
	now := received.local
	// A 201 renews the nonce for the requested TTL. Include retries and
	// rounding down to whole seconds, but placement predates this grant.
	left := DefaultLeaseTtl - time.Second - received.since(renewing)
	if clock.host.IsZero() {
		return now.Add(min(left, expiry.Sub(now))), false
	}
	window := expiry.Sub(clock.host)
	remaining := window - time.Second - received.since(clock.sent)
	// A small clock drift across a second boundary can make 59.996s
	// look like 61s between host stamps. Compare whole seconds only
	// when rejecting implausibly long grants, never for the deadline.
	if window < DefaultLeaseTtl || remaining.Truncate(time.Second) > DefaultLeaseTtl {
		return time.Time{}, false
	}
	// If placement obscures the grant's age, verify it before starting
	// background refresh. Later checks also respect the saved host bound.
	if clock.initial {
		return now.Add(left), remaining <= time.Second && left > time.Second
	}

	return now.Add(min(left, remaining)), false
}

func (md *machineDeployment) cleanupCanary(ctx context.Context, lm *groupMachine) (err error) {
	lm.stopRefresh()
	defer func() { err = errors.Join(err, releaseGroupLease(ctx, lm)) }()
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	m := lm.Machine()
	// An expired nonce alone does not fence a delete. Renew the same version
	// and bound the request by the remaining lifetime of the verified lease.
	expiresAt, err := md.renewGroupLease(cleanup, m, lm.clock)
	if err != nil {
		return fmt.Errorf("could not verify lease before removing canary Machine %s: %w", m.ID, err)
	}
	remove, stop := context.WithDeadline(fly.WithoutHTTPRetries(cleanup), expiresAt.Add(-time.Second))
	defer stop()
	if err := machcmd.Destroy(remove, md.app.Name, m, true); err != nil {
		if remove.Err() != context.DeadlineExceeded || !errors.Is(err, context.DeadlineExceeded) || !md.confirmCanaryDestroyed(ctx, m) {
			return fmt.Errorf("remove canary Machine %s: %w", m.ID, err)
		}
	}
	lm.MarkDestroyed()

	return nil
}

// Destruction can outlive the DELETE. Never replay it or extend the lease.
// A missing Machine doesn't prove deletion, so read the current version by ID.
func (md *machineDeployment) confirmCanaryDestroyed(ctx context.Context, m *fly.Machine) bool {
	// A timed-out Destroy hasn't run the Postgres deletion hook.
	if m.ImageRef.Labels["fly.pg-manager"] != "" || m.Config == nil ||
		m.Config.Metadata["fly_canary"] != "true" || m.Config.Metadata[deployUpdateIDMetadataKey] == "" ||
		m.ID == "" || m.Name == "" || m.InstanceID == "" || (m.Version != "" && m.Version != m.InstanceID) {
		return false
	}

	ctx, cancel := context.WithTimeout(fly.WithoutHTTPRetries(ctx), 15*time.Second)
	defer cancel()
	for attempt := range 5 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(3 * time.Second):
			}
		}
		if ctx.Err() != nil {
			return false
		}
		current, err := md.flapsClient.Get(ctx, md.app.Name, m.ID)
		if err != nil || ctx.Err() != nil || current == nil || current.HostStatus != fly.HostStatusOk {
			return false
		}
		if current.ID != m.ID || current.Name != m.Name || current.ImageRef.Labels["fly.pg-manager"] != "" ||
			current.InstanceID != m.InstanceID || (current.Version != "" && current.Version != m.InstanceID) ||
			current.Config == nil || !maps.Equal(current.Config.Metadata, m.Config.Metadata) {
			return false
		}
		if current.State != fly.MachineStateDestroying {
			return current.State == fly.MachineStateDestroyed
		}
	}

	return false
}
