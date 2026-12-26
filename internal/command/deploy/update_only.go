package deploy

import (
	"context"
	"errors"
	"time"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/flyerr"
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

// Neither release commands nor canaries hold leases on the Machines we
// expect to remain. Bound all confirmations together before the first DELETE.
func (md *machineDeployment) confirmUpdateOnlyRemoval(ctx context.Context) error {
	if len(md.updateOnlySurvivors) == 0 {
		return nil
	}
	lookup, cancel := context.WithTimeout(fly.WithoutHTTPRetries(ctx), 2*time.Second)
	defer cancel()
	for _, id := range md.updateOnlySurvivors {
		if lookup.Err() != nil {
			break
		}
		m, err := md.flapsClient.Get(lookup, md.app.Name, id)
		if err == nil && lookup.Err() == nil && mayBePersistent(m) && m.Config != nil && m.ID == id &&
			m.IsFlyAppsPlatform() && !m.IsFlyAppsReleaseCommand() && !m.IsFlyAppsConsole() {
			return ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	return flyerr.WithSuggestion(errors.New("--update-only could not confirm a persistent Fly Launch Machine would remain after removing obsolete groups"),
		"Check `fly status` and deploy the new group first with `fly deploy --process-groups NEW_GROUP`.")
}
