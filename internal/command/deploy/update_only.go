package deploy

import (
	"context"
	"errors"
	"fmt"

	fly "github.com/superfly/fly-go"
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

// Apply the same check to the initial list and the read under the lease.
// A stopped Machine can survive, but a staged launch may still roll back.
func updateOnlySurvivor(m *fly.Machine) bool {
	return mayBePersistent(m) && m.Config != nil && m.IsFlyAppsPlatform() &&
		!m.IsFlyAppsReleaseCommand() && !m.IsFlyAppsConsole() &&
		stagedOriginal(m) == "" && !awaitingCutover(m)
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

// Release the survivor before the normal update phase acquires its own leases.
func (md *machineDeployment) removeWithSurvivor(ctx context.Context, removed []machine.LeasableMachine) (err error) {
	survivor, cause := md.leaseRemovalSurvivor(ctx, removed[0].Machine(), md.updateOnlySurvivors, func(m *fly.Machine) (bool, error) {
		return updateOnlySurvivor(m), nil
	})
	if survivor == nil {
		if ctx.Err() != nil {
			return errors.Join(ctx.Err(), cause)
		}
		err := errors.New("--update-only could not confirm a persistent Fly Launch Machine would remain after removing obsolete groups")
		if cause != nil {
			err = fmt.Errorf("%w: %w", err, cause)
		}

		return flyerr.WithSuggestion(err, "Check `fly status` and wait for other deploys to finish. To deploy a new group first, use `fly deploy --process-groups NEW_GROUP`.")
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
