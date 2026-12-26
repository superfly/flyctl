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
		"Check both Machines with `fly status`. If the original still exists, keep it and remove the staged Machine before retrying. If the original is gone, start and uncordon the staged Machine.")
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
	lease, err := md.acquireMachineLease(ctx, original.ID)
	if err != nil {
		return lm, err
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
	expires, err := md.renewGroupLease(ctx, m)
	if err != nil {
		return lm, err
	}
	deadline := min(lease.Data.ExpiresAt, expires.Unix()) - 1
	if deadline <= time.Now().Unix() {
		return lm, errors.New("lease expired before process group change")
	}
	if err := ctx.Err(); err != nil {
		return lm, err
	}

	// Once DELETE starts, finish activation even if the caller cancels.
	// An unknown outcome must never start a second copy of a worker.
	remove, stop := context.WithDeadline(fly.WithoutHTTPRetries(context.WithoutCancel(ctx)), time.Unix(deadline, 0))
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
	if _, err := md.flapsClient.Start(activate, md.app.Name, m.ID, m.LeaseNonce); err != nil {
		return lm, fmt.Errorf("starting staged Machine %s: %w", m.ID, err)
	}
	if err := md.flapsClient.Uncordon(activate, md.app.Name, m.ID, m.LeaseNonce); err != nil {
		return lm, fmt.Errorf("uncordoning staged Machine %s: %w", m.ID, err)
	}
	lm.skipLaunch = false

	return lm, nil
}
