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

const stagedGroupKey = "fly_flyctl_staged_for"

func canStageGroupChange(diff ProcessGroupsDiff) bool {
	if len(diff.machinesToRemove) != 1 || len(diff.groupsNeedingMachines) != 1 {
		return false
	}
	m := diff.machinesToRemove[0].Machine()
	return persistentMachine(m) && m.Version != "" && len(m.Config.Mounts) == 0
}

func unfinishedGroup(id, original string) error {
	return flyerr.WithSuggestion(fmt.Errorf("Machine %s was staged to replace %s and may still be stopped or cordoned", id, original),
		"Check `fly status`, `fly releases` and both Machine versions with `fly machine status ID`. Wait for competing deploys to finish. Verify which Machine should serve this group before starting, uncordoning or removing anything. Another replacement may already be running even if the original is gone.")
}

// Only the create can settle eligibility. Reuse the tagged group launch
// and its lost-response recovery, without running two copies of a worker.
func (md *machineDeployment) stageGroup(ctx context.Context, name string, original *fly.Machine) (lm *groupMachine, err error) {
	lm, err = md.createGroupMachine(ctx, name, func(o *spawnOptions) { o.stageFor = original.ID })
	if lm == nil {
		return nil, err
	}
	m := lm.Machine()
	defer func() {
		if err != nil {
			err = errors.Join(err, unfinishedGroup(m.ID, original.ID))
		}
	}()
	if err != nil {
		return lm, err
	}
	if m.ID == "" || m.ID == original.ID || m.Version == "" || !m.Cordoned ||
		m.GetMetadataByKey(stagedGroupKey) != original.ID || m.ProcessGroup() != name {
		return lm, errors.New("could not verify the staged process group")
	}
	if err := lm.WaitForState(ctx, fly.MachineStateStopped, md.waitTimeout, machine.WithJustCreated(), machine.WithVersion(m.Version)); err != nil {
		return lm, fmt.Errorf("waiting for staged Machine %s: %w", m.ID, err)
	}
	// The release and new launch can take time. Recheck ownership and
	// version for both identities before committing to the cutover.
	// A force delete can wait for shutdown well beyond the default 13s
	// launch lease. Cover the supported stop window and the response.
	shutdown := time.Minute
	if stop := original.Config.StopConfig; stop != nil && stop.Timeout != nil {
		shutdown = min(5*time.Minute, max(shutdown, stop.Timeout.Duration))
	}
	ttl := int(shutdown/time.Second) + 30
	lease, err := md.flapsClient.AcquireLease(ctx, md.app.Name, original.ID, &ttl)
	if err != nil {
		return lm, err
	}
	if lease == nil || lease.Data == nil || lease.Data.Nonce == "" {
		return lm, fmt.Errorf("missing lease on original Machine %s", original.ID)
	}
	old := *original
	old.LeaseNonce = lease.Data.Nonce
	defer func() {
		if old.LeaseNonce != "" {
			held := machine.NewLeasableMachine(md.flapsClient, md.io, md.app.Name, &old, false)
			err = errors.Join(err, releaseGroupLease(ctx, held))
		}
	}()
	if lease.Status != "success" || lease.Data.Version != old.Version {
		return lm, fmt.Errorf("original Machine %s changed during deploy", old.ID)
	}
	if _, err := md.renewGroupLease(ctx, m); err != nil {
		return lm, err
	}
	deadline := time.Unix(lease.Data.ExpiresAt-1, 0)
	if time.Until(deadline) < shutdown+5*time.Second {
		return lm, errors.New("insufficient lease time for process group change")
	}
	if err := ctx.Err(); err != nil {
		return lm, err
	}

	// Once DELETE starts, finish activation even if the caller cancels.
	// An unknown outcome must never start a second copy of a worker.
	remove, stop := context.WithDeadline(fly.WithoutHTTPRetries(context.WithoutCancel(ctx)), deadline)
	defer stop()
	if err := machcmd.Destroy(remove, md.app.Name, &old, true); err != nil {
		return lm, err
	}
	old.LeaseNonce = ""
	timeout := md.waitTimeout
	if timeout <= 0 {
		timeout = DefaultWaitTimeout
	}
	activate, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	if _, err := md.renewGroupLease(activate, m); err != nil {
		return lm, err
	}
	if _, err := md.flapsClient.Start(activate, md.app.Name, m.ID, m.LeaseNonce); err != nil {
		return lm, fmt.Errorf("starting staged Machine %s: %w", m.ID, err)
	}
	if _, err := md.renewGroupLease(activate, m); err != nil {
		return lm, err
	}
	if err := md.flapsClient.Uncordon(activate, md.app.Name, m.ID, m.LeaseNonce); err != nil {
		return lm, fmt.Errorf("uncordoning staged Machine %s: %w", m.ID, err)
	}
	// A future manual cordon must not look like an interrupted rename.
	cleanup, done := context.WithTimeout(fly.WithoutHTTPRetries(activate), 2*time.Second)
	defer done()
	if err := md.flapsClient.DeleteMetadata(cleanup, md.app.Name, m.ID, stagedGroupKey); err != nil {
		fmt.Fprintf(md.io.ErrOut, "Warning: Machine %s is active but its staging marker could not be cleared: %v\n", m.ID, err)
	}
	lm.skipLaunch = false

	return lm, nil
}
