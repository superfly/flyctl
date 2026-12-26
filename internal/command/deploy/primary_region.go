package deploy

import (
	"context"
	"errors"
	"fmt"
	"maps"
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
	md.stageGroupChange = false
	region := flag.NormalizeRegion(md.appConfig.PrimaryRegion)
	if md.restartOnly || ctx.Value(deploycontext.IsFirstLaunchKey) == true {
		return nil
	}
	// An interrupted rename can leave the new group present but cordoned.
	// The old Machine may already be gone. A normal update of a stopped
	// Machine would leave it stopped and report success.
	for _, lm := range md.machineSet.GetMachines() {
		m := lm.Machine()
		if original := m.GetMetadataByKey(stagedGroupKey); original != "" && m.Cordoned {
			return unfinishedGroup(m.ID, original)
		}
	}
	if md.volumeRegions[region] {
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
	for _, r := range md.retainedMachines {
		if r == region {
			return nil
		}
	}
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
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if removing && (deprecated || err != nil) {
		if !canStageGroupChange(diff) {
			if err != nil {
				return err
			}
			return groupRemovalError(ctx, region)
		}
		md.stageGroupChange = true
	}
	if !deprecated {
		return nil
	}

	fmt.Fprintf(md.io.ErrOut, "Warning: Primary region %s is deprecated. Your organization may not be able to create Machines or volumes there.\n", region)
	if md.io.IsInteractive() && !env.IsCI() && (md.ignoreYesFlag || !flag.GetYes(ctx)) {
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

func groupRemovalError(ctx context.Context, region string) error {
	err := fmt.Errorf("deploy would remove existing Machines before creating new ones in deprecated region %s", region)
	hint := "Keep the old process groups. If the groups can run together, use `fly deploy --process-groups NEW_GROUP` first, verify it with `fly status`, then deploy normally. "

	return flyerr.Expected(flyerr.WithSuggestion(err, hint+regionAdvice(ctx)))
}

// The release command and canaries run after preflight. No lease protects
// the Machines we expect to remain when we remove obsolete process groups.
func (md *machineDeployment) checkGroupRemoval(ctx context.Context, diff ProcessGroupsDiff) error {
	if len(diff.machinesToRemove) == 0 || md.restartOnly || md.stageGroupChange {
		return nil
	}
	region := flag.NormalizeRegion(md.appConfig.PrimaryRegion)
	if md.updateOnly || len(diff.groupsNeedingMachines) == 0 || ctx.Value(deploycontext.IsFirstLaunchKey) == true ||
		len(region) != 3 || region == "any" || region == "usa" {
		return nil
	}

	// Preflight may have run before a long release command or canary.
	md.inventoryRegions = nil
	md.volumeRegions = nil
	deprecated, err := md.checkRegion(ctx, region, true)
	if ctx.Err() != nil || (err == nil && !deprecated) {
		return ctx.Err()
	}
	peers := make(regionalPeers)
	maps.Copy(peers, md.retainedMachines)
	for _, lm := range md.machineSet.GetMachines() {
		if m := lm.Machine(); persistentMachine(m) && diff.groupsToRemove[m.ProcessGroup()] == 0 {
			peers[m.ID] = m.Region
		}
	}
	if md.confirmPeer(ctx, peers, region) || ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}

	return groupRemovalError(ctx, region)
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
	md.loadRegions(ctx)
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
		return false, flyerr.WithSuggestion(err, "Check `fly platform regions` and retry. If the groups can run together, deploy the new group first with `fly deploy --process-groups NEW_GROUP` and verify it with `fly status`.")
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
	if md.volumeRegions == nil {
		scoped := requestauth.WithOrganizations(ctx, uint64(md.app.Organization.InternalNumericID))
		lookup, cancel := context.WithTimeout(fly.WithoutHTTPRetries(scoped), 2*time.Second)
		defer cancel()
		if volumes, err := md.flapsClient.GetVolumes(lookup, md.app.Name); err == nil {
			md.volumeRegions = createdVolumeRegions(volumes)
		}
	}

	return md.volumeRegions[region]
}

const replacementRegionAdvice = "Changing `--primary-region` won't move existing Machines. Check `fly status`. If another Machine stays in this region, retry after its update finishes. Otherwise choose a destination with `fly platform regions` and migrate the affected Machines and volumes."

type regionalPeers map[string]string

func (md *machineDeployment) retainMachineRegion(m *fly.Machine) {
	if persistentMachine(m) {
		if md.retainedMachines == nil {
			md.retainedMachines = make(regionalPeers)
		}
		md.retainedMachines[m.ID] = m.Region
	}
}

func (md *machineDeployment) confirmPeer(ctx context.Context, peers regionalPeers, region string) bool {
	scoped := requestauth.WithOrganizations(ctx, uint64(md.app.Organization.InternalNumericID))
	lookup, cancel := context.WithTimeout(fly.WithoutHTTPRetries(scoped), 2*time.Second)
	defer cancel()
	for id, current := range peers {
		if lookup.Err() != nil {
			break
		}
		if current != region {
			continue
		}
		m, err := md.flapsClient.Get(lookup, md.app.Name, id)
		if err == nil && lookup.Err() == nil && persistentMachine(m) && m.ID == id && m.Region == region {
			return true
		}
	}

	return false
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
