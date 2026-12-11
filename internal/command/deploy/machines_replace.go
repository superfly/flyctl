package deploy

import (
	"context"
	"fmt"
	"maps"
	"time"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/machine"
)

// The marker lets a new flyctl process recognize a cutover whose in-memory
// state it no longer owns. It never authorizes deleting the named Machine.
const replacementOriginalKey = "fly_flyctl_replacement_for"

type stagedReplacement struct {
	originalInstance string
	input            fly.LaunchMachineInput
	machine          *fly.Machine
	destroyed        bool
	launchErr        error
	ready            bool
	started          bool
	startErr         error
}

func (md *machineDeployment) replaceMachineCreateFirst(ctx context.Context, originalID string, original machine.LeasableMachine, input fly.LaunchMachineInput) (*fly.Machine, error) {
	var originalInstance string
	if original != nil {
		originalInstance = original.Machine().InstanceID
	}
	entry, resuming := md.stagedReplacements.LoadOrStore(originalID, &stagedReplacement{input: input, originalInstance: originalInstance})
	stage := entry.(*stagedReplacement)
	input = stage.input // Keep the original launch intent and secrets version through recovery.
	if !stage.destroyed && (original == nil || !original.HasLease() || original.Machine().HostStatus != fly.HostStatusOk ||
		originalInstance == "") {
		return nil, &unrecoverableError{fmt.Errorf("cannot confirm ownership of original Machine %s; inspect the app's Machines and retry once its host is reachable", originalID)}
	}
	if !stage.destroyed && originalInstance != stage.originalInstance {
		return nil, &unrecoverableError{fmt.Errorf("original Machine %s changed since its replacement was staged; inspect both Machines before retrying", originalID)}
	}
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

	if resuming && stage.destroyed {
		fresh, err := md.flapsClient.Get(ctx, md.app.Name, replacement.ID)
		if err != nil {
			return nil, fmt.Errorf("checking replacement %s before resuming activation: %w", replacement.ID, err)
		}
		if fresh == nil || fresh.ID != replacement.ID || fresh.HostStatus != fly.HostStatusOk || replacement.InstanceID == "" ||
			fresh.InstanceID != replacement.InstanceID || fresh.GetMetadataByKey(replacementOriginalKey) != originalID {
			return nil, &unrecoverableError{fmt.Errorf("replacement Machine %s changed after deletion of original %s; inspect it before activating", replacement.ID, originalID)}
		}
	}
	if !stage.ready {
		if err := lm.WaitForState(ctx, fly.MachineStateStopped, md.waitTimeout, machine.WithJustCreated(), machine.WithVersion(replacement.Version)); err != nil {
			return nil, fmt.Errorf("waiting for staged Machine %s to be ready: %w", replacement.ID, err)
		}
		stage.ready = true
	}

	if !stage.destroyed {
		if err := md.destroyLeasedOriginal(ctx, original, stage.originalInstance, lm); err != nil {
			return nil, err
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

// Destroy can also acknowledge an already deleted Machine. Only accept a
// response within a lease interval in which we observed this original active.
func (md *machineDeployment) destroyLeasedOriginal(ctx context.Context, original machine.LeasableMachine, originalInstance string, staged machine.LeasableMachine) error {
	replacement := staged.Machine()
	replacementID := replacement.ID
	source := original.Machine()
	ttl := deploymentLeaseDuration(&md.leaseTimeout).Truncate(time.Second)
	// Server lease expirations are integral seconds. Start the clock before
	// renewal so network latency cannot extend the local ownership window.
	deadline := time.Now().Add(ttl - time.Second)
	cutover, cancel := context.WithDeadline(fly.WithoutHTTPRetries(ctx), deadline)
	defer cancel()
	if err := original.RefreshLease(cutover, ttl); err != nil {
		return fmt.Errorf("renewing lease on original Machine %s before activating %s: %w", source.ID, replacementID, err)
	}
	if err := staged.RefreshLease(cutover, ttl); err != nil {
		return fmt.Errorf("renewing lease on staged Machine %s before deleting %s: %w", replacementID, source.ID, err)
	}
	fresh, err := md.flapsClient.Get(cutover, md.app.Name, replacementID)
	if err != nil {
		return fmt.Errorf("checking staged Machine %s: %w", replacementID, err)
	}
	if fresh == nil || fresh.ID != replacementID || fresh.HostStatus != fly.HostStatusOk || replacement.InstanceID == "" ||
		fresh.InstanceID != replacement.InstanceID || !fresh.Cordoned || fresh.State != fly.MachineStateStopped ||
		fresh.GetMetadataByKey(replacementOriginalKey) != source.ID {
		return &unrecoverableError{fmt.Errorf("staged Machine %s changed before deletion of original %s", replacementID, source.ID)}
	}
	// Check control permission while both Machines still exist.
	if err := staged.Cordon(cutover); err != nil {
		return fmt.Errorf("confirming control of replacement Machine %s before deleting %s: %w", replacementID, source.ID, err)
	}
	current, err := md.flapsClient.Get(cutover, md.app.Name, source.ID)
	if err != nil {
		return fmt.Errorf("checking original Machine %s before activating %s: %w", source.ID, replacementID, err)
	}
	sameInstance := func(m *fly.Machine) bool {
		return m != nil && m.ID == source.ID && m.InstanceID == originalInstance && m.HostStatus == fly.HostStatusOk
	}
	if !sameInstance(current) || current.State == "" || !current.IsActive() {
		return &unrecoverableError{fmt.Errorf("original Machine %s changed before cutover; replacement %s remains cordoned", source.ID, replacementID)}
	}
	if err := cutover.Err(); err != nil {
		return fmt.Errorf("checking original Machine %s before deleting: %w", source.ID, err)
	}
	destroyErr := original.Destroy(cutover, true)
	if destroyErr != nil && !launchOutcomeUnknown(destroyErr) {
		return fmt.Errorf("destroying original Machine %s before activating replacement %s: %w", source.ID, replacementID, destroyErr)
	}
	// A foreign host can acknowledge a tombstone while the source host still
	// has a live Machine. Require a terminal read from the original host,
	// even when DELETE succeeded or its response was lost.
	after, err := md.flapsClient.Get(cutover, md.app.Name, source.ID)
	if err == nil && sameInstance(after) && after.State == fly.MachineStateDestroyed && time.Now().Before(deadline) && cutover.Err() == nil {
		return nil
	}
	if destroyErr != nil {
		return fmt.Errorf("destroying original Machine %s before activating replacement %s: %w", source.ID, replacementID, destroyErr)
	}
	if err != nil {
		return &unrecoverableError{fmt.Errorf("checking deletion of original Machine %s; replacement %s remains cordoned: %w", source.ID, replacementID, err)}
	}

	return &unrecoverableError{fmt.Errorf("could not confirm original Machine %s was destroyed on its host within its lease; replacement %s remains cordoned", source.ID, replacementID)}
}
