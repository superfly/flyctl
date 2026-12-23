package deploy

import (
	"context"
	"errors"
	"fmt"
	"time"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/command/deploycontext"
	"github.com/superfly/flyctl/internal/env"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/requestauth"
)

// A deprecated region can still accept creates for an organization with
// resources there, even in another app. Only the create can settle that.
func (md *machineDeployment) checkPrimaryRegion(ctx context.Context) error {
	region := flag.NormalizeRegion(md.appConfig.PrimaryRegion)
	if md.restartOnly || ctx.Value(deploycontext.IsFirstLaunchKey) == true || md.retainedRegions[region] || md.volumeRegions[region] {
		return nil
	}
	if len(region) != 3 || region == "any" || region == "usa" {
		return nil
	}

	diff := md.resolveProcessGroupChanges()
	newGroups := !md.updateOnly && len(diff.groupsNeedingMachines) > 0
	release := !md.skipReleaseCommand && md.appConfig.Deploy != nil && md.appConfig.Deploy.ReleaseCommand != ""
	canary := md.strategy == "canary" && !md.isFirstDeploy
	volumes := md.isFirstDeploy && len(md.appConfig.Mounts) > 0
	if !newGroups && !release && !canary && !volumes {
		return nil
	}

	// Don't warn when we already know of a resource that will stay there.
	for _, lm := range md.machineSet.GetMachines() {
		m := lm.Machine()
		if m.Region == region && persistentMachine(m) && diff.groupsToRemove[m.ProcessGroup()] == 0 {
			return nil
		}
	}

	// Deploy removes obsolete groups before creating new ones. Removing the
	// last Machine in this region can itself make the next create ineligible.
	removing := newGroups && len(diff.machinesToRemove) != 0
	deprecated, err := md.checkRegion(ctx, region, removing)
	if err != nil || !deprecated {
		return err
	}
	if removing {
		err := fmt.Errorf("deploy would remove existing Machines before creating new ones in deprecated region %s", region)
		hint := "Keep the old process groups until the new ones are running, or change the primary region. "

		return flyerr.Expected(flyerr.WithSuggestion(err, hint+regionAdvice(ctx)))
	}

	fmt.Fprintf(md.io.ErrOut, "Warning: Primary region %s is deprecated. Your organization may not be able to create Machines or volumes there.\n", region)
	if md.io.IsInteractive() && !env.IsCI() && !flag.GetYes(ctx) {
		ok, err := prompt.Confirmf(ctx, "Try deploying to %s anyway?", region)
		if err != nil {
			return err
		}
		if !ok {
			return flyerr.Expected(flyerr.WithSuggestion(errors.New("deployment cancelled"), regionAdvice(ctx)))
		}
	}

	return ctx.Err()
}

// Bluegreen may already have listed regions to verify missing groups.
func (md *machineDeployment) loadRegions(ctx context.Context) {
	if md.inventoryRegions != nil {
		return
	}
	scoped := requestauth.WithOrganizations(ctx, uint64(md.app.Organization.InternalNumericID))
	lookup, cancel := context.WithTimeout(fly.WithoutHTTPRetries(scoped), 2*time.Second)
	defer cancel()
	if regions, err := md.flapsClient.GetRegions(lookup); err == nil {
		md.inventoryRegions = regions
	}
}

// An optional warning can be skipped on lookup failure. Before deleting a
// Machine we need either an open region or evidence that a resource stays.
func (md *machineDeployment) checkRegion(ctx context.Context, region string, removing bool) (bool, error) {
	if removing {
		md.replacementRegions.Do(func() { md.loadRegions(ctx) })
	} else {
		md.loadRegions(ctx)
	}
	var match *fly.Region
	if md.inventoryRegions != nil {
		for _, r := range md.inventoryRegions.Regions {
			if r.Code == region {
				match = &r
				break
			}
		}
	}
	if ctx.Err() != nil || (match != nil && !match.Deprecated) {
		return false, ctx.Err()
	}
	if !removing {
		return match != nil, nil
	}
	if md.hasRegionalVolume(ctx, region) || ctx.Err() != nil {
		return false, ctx.Err()
	}
	if match == nil {
		err := fmt.Errorf("could not verify whether region %s accepts new Machines before removing existing ones", region)
		return false, flyerr.WithSuggestion(err, "Check `fly platform regions` and retry the deploy when the region is available.")
	}

	return true, nil
}

func createdVolumeRegions(volumes []fly.Volume) map[string]bool {
	regions := make(map[string]bool)
	for _, v := range volumes {
		if v.State == "created" {
			regions[v.Region] = true
		}
	}

	return regions
}

// Removing the last mount skips setVolumes. A volume still attached to a
// Machine may already be scheduled for deletion and no longer count.
func (md *machineDeployment) hasRegionalVolume(ctx context.Context, region string) bool {
	md.replacementVolumes.Do(func() {
		if md.volumeRegions != nil {
			return
		}
		scoped := requestauth.WithOrganizations(ctx, uint64(md.app.Organization.InternalNumericID))
		lookup, cancel := context.WithTimeout(fly.WithoutHTTPRetries(scoped), 2*time.Second)
		defer cancel()
		if volumes, err := md.flapsClient.GetVolumes(lookup, md.app.Name); err == nil {
			md.volumeRegions = createdVolumeRegions(volumes)
		}
	})

	return md.volumeRegions[region]
}

const replacementRegionAdvice = "Changing `--primary-region` won't move existing Machines. Use `fly status` to check their regions and `fly platform regions` to choose a destination. Migrate the affected Machines and any volumes before retrying."

func persistentMachine(m *fly.Machine) bool {
	return m != nil && m.ID != "" && m.Region != "" && m.IsActive() && m.State != fly.MachineStateArchived &&
		m.Config != nil && !m.Config.AutoDestroy && m.Config.Metadata["fly_canary"] != "true"
}

func (md *machineDeployment) retainMachineRegion(m *fly.Machine) {
	if !persistentMachine(m) {
		return
	}
	if md.retainedRegions == nil {
		md.retainedRegions = make(map[string]bool)
	}
	md.retainedRegions[m.Region] = true
}

func canCreateFirst(current, desired *fly.MachineConfig) bool {
	return len(current.Mounts) == 0 && len(desired.Mounts) == 0 && desired.Spot == nil
}

// Even if the in-place update fails, this Machine will stay in the region
// until its replacement exists. Never count a second destroy-first target.
func (md *machineDeployment) recordCreateFirst(m *fly.Machine, desired *fly.MachineConfig) {
	if persistentMachine(m) && desired != nil && !desired.AutoDestroy && canCreateFirst(m.Config, desired) {
		md.createFirstByRegion[m.Region] = m.ID
	}
}

func (md *machineDeployment) checkReplacementRegion(ctx context.Context, id, region string) error {
	if md.restartOnly || ctx.Value(deploycontext.IsFirstLaunchKey) == true || region == "" || md.retainedRegions[region] {
		return ctx.Err()
	}
	if sibling := md.createFirstByRegion[region]; sibling != "" && sibling != id {
		return ctx.Err()
	}
	deprecated, err := md.checkRegion(ctx, region, true)
	if err != nil {
		return &unrecoverableError{err: err}
	}
	if !deprecated {
		return nil
	}
	err = fmt.Errorf("replacing Machine %s would destroy it before creating its replacement in deprecated region %s", id, region)

	return &unrecoverableError{err: flyerr.Expected(flyerr.WithSuggestion(err, replacementRegionAdvice))}
}

func regionAdvice(ctx context.Context) string {
	const choose = "Choose a region from `fly platform regions`. "
	if _, ok := flagctx.Lookup(ctx); ok && flag.GetString(ctx, "from-manifest") != "" {
		return choose + "Regenerate the deploy manifest with `--primary-region REGION` before resuming it."
	}

	return choose + "Set `primary_region` in fly.toml or retry with `fly deploy --primary-region REGION`. This does not move existing Machines or volumes."
}

func isRegionRefusal(ctx context.Context, err error) bool {
	var apiErr *flaps.FlapsError
	return ctx.Value(deploycontext.IsFirstLaunchKey) != true && errors.As(err, &apiErr) && flyerr.IsDeprecatedRegionRefusal(apiErr)
}

func withRegionAdvice(ctx context.Context, err error) error {
	if isRegionRefusal(ctx, err) {
		return flyerr.WithSuggestion(err, regionAdvice(ctx))
	}

	return err
}
