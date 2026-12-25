package deploy

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/samber/lo"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/machine"
)

const composeReplacementReleaseKey = "fly_flyctl_replacement_release"

type stagedReplacement struct {
	input     fly.LaunchMachineInput
	machine   *fly.Machine
	destroyed bool
	launchErr error
	ready     bool
	started   bool
}

func (md *machineDeployment) replaceMachineCreateFirst(ctx context.Context, originalID string, original machine.LeasableMachine, input fly.LaunchMachineInput) (*fly.Machine, error) {
	// A retry ID can also identify an in-place update, and is absent
	// without retries. Record which Compose release staged this Machine.
	if md.composeProjectImage != nil && md.releaseId != "" {
		cfg := *input.Config
		cfg.Metadata = lo.Assign(cfg.Metadata, map[string]string{composeReplacementReleaseKey: md.releaseId})
		input.Config = &cfg
	}
	entry, _ := md.stagedReplacements.LoadOrStore(originalID, &stagedReplacement{input: input})
	stage := entry.(*stagedReplacement)
	input = stage.input // Keep the original launch intent and secrets version through recovery.
	var expiresAt time.Time
	if stage.machine == nil {
		if stage.launchErr != nil {
			return nil, stage.launchErr
		}
		cfg := *input.Config
		// Cordoning blocks proxy autostart. Schedules and standby failover
		// have their own start paths, so enable them only after cutover.
		cfg.Schedule = ""
		cfg.Standbys = nil
		stoppedInput := input
		stoppedInput.Config = &cfg
		stoppedInput.SkipLaunch = true
		stoppedInput.SkipServiceRegistration = true
		stoppedInput.LeaseTTL = max(1, int(md.leaseTimeout.Seconds()))
		expiresAt = launchLeaseDeadline(time.Now(), stoppedInput.LeaseTTL)
		created, err := md.launchPlannedMachine(ctx, stoppedInput)
		if err != nil {
			if !machineWriteOutcomeUnknown(err) {
				md.stagedReplacements.Delete(originalID)
			} else {
				stage.launchErr = err
			}

			return nil, err
		}
		snapshot := *created
		stage.machine = &snapshot
	}

	replacement := *stage.machine
	if replacement.LeaseNonce == "" {
		var lease *fly.MachineLease
		var err error
		if stage.launchErr != nil {
			// The launch may still hold the lease whose nonce was in the
			// lost response. Wait for expiry without using a listed nonce.
			leaseCtx, cancel := context.WithTimeout(ctx, md.leaseTimeout+time.Second)
			lease, err = md.acquireLeaseAfterLostLaunch(leaseCtx, replacement.ID, max(1, int(md.leaseTimeout.Seconds())))
			cancel()
		} else {
			lease, err = md.acquireMachineLease(ctx, replacement.ID)
		}
		if err != nil {
			return nil, err
		}
		replacement.LeaseNonce = lease.Data.Nonce
		expiresAt = time.Unix(lease.Data.ExpiresAt, 0)
		stage.launchErr = nil
	}
	stage.machine.LeaseNonce = ""
	lm := machine.NewLeasableMachineWithExpiry(md.flapsClient, md.io, md.app.Name, &replacement, false, expiresAt)
	defer releaseLease(ctx, lm)
	if md.leaseDelayBetween > 0 {
		lm.StartBackgroundLeaseRefresh(context.WithoutCancel(ctx), md.leaseTimeout, md.leaseDelayBetween)
	}

	if !stage.ready {
		if err := lm.WaitForState(ctx, fly.MachineStateStopped, md.waitTimeout, machine.WithJustCreated(), machine.WithVersion(replacement.Version)); err != nil {
			return nil, fmt.Errorf("waiting for staged Machine %s to be ready: %w", replacement.ID, err)
		}
		stage.ready = true
	}

	// Honor cancellation before DELETE. Once it starts, a sibling failure
	// must not leave the replacement stopped and cordoned.
	if err := ctx.Err(); err != nil && !stage.destroyed {
		return nil, err
	}
	timeout := md.waitTimeout
	if timeout <= 0 {
		timeout = DefaultWaitTimeout
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()

	md.replacements.cutover(originalID, &replacement)
	if !stage.destroyed {
		destroy := func(ctx context.Context) error {
			if original != nil && original.Machine().HostStatus != fly.HostStatusUnreachable {
				return original.Destroy(ctx, true)
			}

			return md.destroyMachine(ctx, originalID, "")
		}
		// Retry a lost reply, but require an acknowledgement. Even after a
		// timeout, a 404 can mean another deploy replaced the original.
		err := destroy(fly.WithoutHTTPRetries(ctx))
		if machineWriteOutcomeUnknown(err) {
			err = destroy(ctx)
		}
		if errors.Is(err, flaps.ErrFlapsNotFound) {
			return nil, &unrecoverableError{err: fmt.Errorf("cannot confirm deletion of original Machine %s, leaving replacement %s stopped and cordoned: %w", originalID, replacement.ID, err)}
		}
		if err != nil {
			return nil, fmt.Errorf("destroying original Machine %s before activating replacement %s: %w", originalID, replacement.ID, err)
		}
		stage.destroyed = true
	}

	if input.Config.Schedule != replacement.Config.Schedule || len(input.Config.Standbys) != len(replacement.Config.Standbys) {
		restore := input
		restore.ID = replacement.ID
		restore.SkipLaunch = true
		updated, err := md.flapsClient.Update(ctx, md.app.Name, restore, replacement.LeaseNonce)
		if err != nil {
			return nil, fmt.Errorf("restoring automatic start settings on replacement %s: %w", replacement.ID, err)
		}
		snapshot := *updated
		snapshot.LeaseNonce = ""
		stage.machine = &snapshot
		stage.ready = false
		updatedMachine := machine.NewLeasableMachine(md.flapsClient, md.io, md.app.Name, &snapshot, false)
		if err := updatedMachine.WaitForState(ctx, fly.MachineStateStopped, md.waitTimeout, machine.WithVersion(snapshot.Version)); err != nil {
			return nil, fmt.Errorf("waiting for restored settings on replacement %s: %w", replacement.ID, err)
		}
		stage.ready = true
	}

	if !input.SkipLaunch && !stage.started {
		if _, err := md.flapsClient.Start(ctx, md.app.Name, replacement.ID, replacement.LeaseNonce); err != nil {
			return nil, fmt.Errorf("starting replacement Machine %s: %w", replacement.ID, err)
		}
		stage.started = true
	}
	if err := md.flapsClient.Uncordon(ctx, md.app.Name, replacement.ID, replacement.LeaseNonce); err != nil {
		return nil, fmt.Errorf("uncordoning replacement Machine %s: %w", replacement.ID, err)
	}
	accepted := *stage.machine
	accepted.LeaseNonce = ""
	accepted.Cordoned = false
	md.stagedReplacements.Delete(originalID)

	return &accepted, nil
}
