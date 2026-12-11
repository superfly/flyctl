package deploy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"time"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/machine"
)

// The marker lets a new flyctl process recognize a cutover whose in-memory
// state it no longer owns. It never authorizes deleting the named Machine.
const replacementOriginalKey = "fly_flyctl_replacement_for"

type stagedReplacement struct {
	input     fly.LaunchMachineInput
	machine   *fly.Machine
	destroyed bool
	launchErr error
	ready     bool
	started   bool
	startErr  error
}

func (md *machineDeployment) replaceMachineCreateFirst(ctx context.Context, originalID string, original machine.LeasableMachine, input fly.LaunchMachineInput) (*fly.Machine, error) {
	entry, resuming := md.stagedReplacements.LoadOrStore(originalID, &stagedReplacement{input: input})
	stage := entry.(*stagedReplacement)
	input = stage.input // Keep the original launch intent and secrets version through recovery.
	if stage.machine == nil {
		if stage.launchErr != nil {
			return nil, stage.launchErr
		}
		cfg := *input.Config
		cfg.Metadata = replacementMetadata(input.Config.Metadata, originalID)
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
	defer releaseLease(ctx, lm)
	if md.leaseDelayBetween > 0 {
		lm.StartBackgroundLeaseRefresh(ctx, md.leaseTimeout, md.leaseDelayBetween)
	}

	if !stage.ready {
		if err := lm.WaitForState(ctx, fly.MachineStateStopped, md.waitTimeout, machine.WithJustCreated(), machine.WithVersion(replacement.Version)); err != nil {
			return nil, fmt.Errorf("waiting for staged Machine %s to be ready: %w", replacement.ID, err)
		}
		stage.ready = true
	}

	if !stage.destroyed {
		if resuming {
			// Our previous attempt released its lease. Another client may
			// have updated, started or uncordoned this ID in the meantime.
			fresh, err := md.flapsClient.Get(ctx, md.app.Name, replacement.ID)
			if err != nil {
				return nil, fmt.Errorf("checking staged Machine %s: %w", replacement.ID, err)
			}
			if fresh == nil || fresh.ID != replacement.ID || fresh.HostStatus != fly.HostStatusOk || replacement.InstanceID == "" ||
				fresh.InstanceID != replacement.InstanceID || !fresh.Cordoned || fresh.State != fly.MachineStateStopped ||
				fresh.GetMetadataByKey(replacementOriginalKey) != originalID {
				return nil, fmt.Errorf("staged Machine %s changed before deletion of original %s", replacement.ID, originalID)
			}
		}
		// Cordon is idempotent and uses the same control permission on this
		// Machine as Start and Uncordon. Check it while the original exists.
		if err := lm.Cordon(ctx); err != nil {
			return nil, fmt.Errorf("confirming control of replacement Machine %s before deleting %s: %w", replacement.ID, originalID, err)
		}
		// Flaps can acknowledge deletion by recording a tombstone when the
		// host is unreachable. A timeout reaching the old host alone is
		// insufficient to activate the replacement.
		var err error
		if original != nil {
			err = original.Destroy(ctx, true)
		} else {
			// A list can omit the original. Confirm deletion by its ID.
			err = md.destroyMachine(ctx, originalID, "")
		}
		var apiErr *flaps.FlapsError
		if err != nil &&
			(!errors.As(err, &apiErr) || apiErr.ResponseStatusCode != http.StatusNotFound) {
			return nil, fmt.Errorf("destroying original Machine %s before activating replacement %s: %w", originalID, replacement.ID, err)
		}
		stage.destroyed = true
	}

	if input.Config.Schedule != replacement.Config.Schedule || len(input.Config.Standbys) != len(replacement.Config.Standbys) {
		restore := input
		cfg := *restore.Config
		cfg.Metadata = replacementMetadata(cfg.Metadata, originalID)
		restore.Config = &cfg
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

	if !input.SkipLaunch && input.Config.Schedule == "" && !stage.started {
		if stage.startErr == nil {
			_, err := md.flapsClient.Start(fly.WithoutHTTPRetries(ctx), md.app.Name, replacement.ID, replacement.LeaseNonce)
			if err != nil {
				err = fmt.Errorf("starting replacement Machine %s: %w", replacement.ID, err)
				if !launchOutcomeUnknown(err) {
					return nil, err
				}
				stage.startErr = err
			}
		}
		if stage.startErr != nil {
			// A committed start can run to completion before the retry. Never
			// replay it on ambiguous evidence, even if the Machine is stopped.
			current, err := md.flapsClient.Get(ctx, md.app.Name, replacement.ID)
			if err != nil {
				return nil, fmt.Errorf("checking replacement Machine %s after start: %w", replacement.ID, err)
			}
			if current == nil || current.HostStatus != fly.HostStatusOk || current.ID != replacement.ID ||
				stage.machine.InstanceID == "" || current.InstanceID != stage.machine.InstanceID || current.State != fly.MachineStateStarted {
				return nil, fmt.Errorf("could not confirm start of replacement Machine %s; inspect its events before starting it again: %w", replacement.ID, stage.startErr)
			}
		}
		stage.started = true
	}
	if err := md.flapsClient.Uncordon(ctx, md.app.Name, replacement.ID, replacement.LeaseNonce); err != nil {
		return nil, fmt.Errorf("uncordoning replacement Machine %s: %w", replacement.ID, err)
	}
	accepted := *stage.machine
	// Activation has committed. A metadata permission error must not retry
	// the cutover. The next ordinary config update also removes the marker.
	if err := md.flapsClient.DeleteMetadata(ctx, md.app.Name, replacement.ID, replacementOriginalKey); err != nil {
		fmt.Fprintf(md.io.ErrOut, "Warning: replacement Machine %s is active but its staging metadata could not be cleared: %v\n", replacement.ID, err)
	} else {
		cfg := *accepted.Config
		cfg.Metadata = maps.Clone(cfg.Metadata)
		delete(cfg.Metadata, replacementOriginalKey)
		if len(cfg.Metadata) == 0 && input.Config.Metadata == nil {
			cfg.Metadata = nil
		}
		accepted.Config = &cfg
	}
	accepted.LeaseNonce = ""
	accepted.Cordoned = false
	md.stagedReplacements.Delete(originalID)

	return &accepted, nil
}

func replacementMetadata(metadata map[string]string, originalID string) map[string]string {
	result := make(map[string]string, len(metadata)+1)
	maps.Copy(result, metadata)
	result[replacementOriginalKey] = originalID
	return result
}
