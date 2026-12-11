package deploy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/machine"
)

type stagedReplacement struct {
	input     fly.LaunchMachineInput
	machine   *fly.Machine
	destroyed bool
	launchErr error
	ready     bool
	started   bool
}

func (md *machineDeployment) replaceMachineCreateFirst(ctx context.Context, originalID string, original *fly.Machine, input fly.LaunchMachineInput) (*fly.Machine, error) {
	entry, _ := md.stagedReplacements.LoadOrStore(originalID, &stagedReplacement{input: input})
	stage := entry.(*stagedReplacement)
	input = stage.input // Keep the original launch intent and secrets version through recovery.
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
		created, err := md.launchPlannedMachine(ctx, stoppedInput)
		if err != nil {
			if !launchOutcomeUnknown(err) {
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
		stage.launchErr = nil
	}
	stage.machine.LeaseNonce = ""
	lm := machine.NewLeasableMachine(md.flapsClient, md.io, md.app.Name, &replacement, false)
	defer releaseLease(context.WithoutCancel(ctx), lm)
	if md.leaseDelayBetween > 0 {
		lm.StartBackgroundLeaseRefresh(context.WithoutCancel(ctx), md.leaseTimeout, md.leaseDelayBetween)
	}

	if !stage.ready {
		if err := lm.WaitForState(ctx, fly.MachineStateStopped, md.waitTimeout, machine.WithJustCreated(), machine.WithVersion(replacement.Version)); err != nil {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			cleanupErr := lm.Destroy(cleanupCtx, true)
			cancel()
			if cleanupErr == nil {
				md.stagedReplacements.Delete(originalID)
			} else {
				return nil, fmt.Errorf("waiting for staged Machine %s to be ready: %w; cleanup failed: %v", replacement.ID, err, cleanupErr)
			}

			return nil, fmt.Errorf("waiting for staged Machine %s to be ready: %w", replacement.ID, err)
		}
		stage.ready = true
	}

	// Once the replacement is ready, finish the cutover even if a sibling
	// update fails or the deploy is interrupted. Returning after DELETE may
	// leave the app with neither Machine serving.
	cutoverCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), md.waitTimeout)
	defer cancel()

	if !stage.destroyed {
		var nonce string
		if original != nil && original.HostStatus != fly.HostStatusUnreachable {
			nonce = original.LeaseNonce
		}
		// Flaps can acknowledge deletion by recording a tombstone when the
		// host is unreachable. A timeout reaching the old host alone is
		// insufficient to activate the replacement.
		var apiErr *flaps.FlapsError
		if err := md.destroyMachine(cutoverCtx, originalID, nonce); err != nil &&
			(!errors.As(err, &apiErr) || apiErr.ResponseStatusCode != http.StatusNotFound) {
			return nil, fmt.Errorf("destroying original Machine %s before activating replacement %s: %w", originalID, replacement.ID, err)
		}
		stage.destroyed = true
	}

	if input.Config.Schedule != replacement.Config.Schedule || len(input.Config.Standbys) != len(replacement.Config.Standbys) {
		restore := input
		restore.ID = replacement.ID
		restore.SkipLaunch = true
		updated, err := md.flapsClient.Update(cutoverCtx, md.app.Name, restore, replacement.LeaseNonce)
		if err != nil {
			return nil, fmt.Errorf("restoring automatic start settings on replacement %s: %w", replacement.ID, err)
		}
		snapshot := *updated
		snapshot.LeaseNonce = ""
		stage.machine = &snapshot
		stage.ready = false
		updatedMachine := machine.NewLeasableMachine(md.flapsClient, md.io, md.app.Name, &snapshot, false)
		if err := updatedMachine.WaitForState(cutoverCtx, fly.MachineStateStopped, md.waitTimeout, machine.WithVersion(snapshot.Version)); err != nil {
			return nil, fmt.Errorf("waiting for restored settings on replacement %s: %w", replacement.ID, err)
		}
		stage.ready = true
	}

	if !input.SkipLaunch && input.Config.Schedule == "" && !stage.started {
		if _, err := md.flapsClient.Start(cutoverCtx, md.app.Name, replacement.ID, replacement.LeaseNonce); err != nil {
			return nil, fmt.Errorf("starting replacement Machine %s: %w", replacement.ID, err)
		}
		stage.started = true
	}
	if err := md.flapsClient.Uncordon(cutoverCtx, md.app.Name, replacement.ID, replacement.LeaseNonce); err != nil {
		return nil, fmt.Errorf("uncordoning replacement Machine %s: %w", replacement.ID, err)
	}
	accepted := *stage.machine
	accepted.LeaseNonce = ""
	accepted.Cordoned = false
	md.stagedReplacements.Delete(originalID)

	return &accepted, nil
}
