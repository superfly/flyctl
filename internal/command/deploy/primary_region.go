package deploy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/distribution/reference"
	"github.com/oklog/ulid/v2"
	"github.com/opencontainers/go-digest"
	"github.com/spf13/viper"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/flyctl"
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
	diff := md.resolveProcessGroupChanges()
	if err := md.checkStagedGroups(diff); err != nil {
		return err
	}
	if md.volumeRegions[region] {
		return nil
	}
	if len(region) != 3 || region == "any" || region == "usa" {
		return nil
	}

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

func (md *machineDeployment) retainFilteredMachine(m *fly.Machine) {
	if stagedOriginal(m) != "" {
		md.filteredStages = append(md.filteredStages, m)
		return
	}
	md.retainMachineRegion(m)
}

// A filter can hide an unfinished rename. Do not recreate its group
// or change the original, but allow unrelated targeted updates.
func (md *machineDeployment) checkStagedGroups(diff ProcessGroupsDiff) error {
	for _, lm := range md.machineSet.GetMachines() {
		if err := checkStagedGroup(lm.Machine()); err != nil {
			return err
		}
	}
	for _, staged := range md.filteredStages {
		if !md.updateOnly && diff.groupsNeedingMachines[md.machineProcessGroup(staged)] {
			return unfinishedGroup(staged.ID, stagedOriginal(staged))
		}
		if err := md.checkStagedTarget(staged); err != nil {
			return err
		}
	}

	return nil
}

// A survivor read under a lease can reveal a stage absent from the list.
func (md *machineDeployment) checkStagedTarget(m *fly.Machine) error {
	original := stagedOriginal(m)
	if original == "" {
		return nil
	}
	for _, lm := range md.machineSet.GetMachines() {
		if id := lm.Machine().ID; id == original || id == m.ID {
			return unfinishedGroup(m.ID, original)
		}
	}

	return nil
}

func checkStagedGroup(m *fly.Machine) error {
	if original := stagedOriginal(m); original != "" {
		return unfinishedGroup(m.ID, original)
	}

	return nil
}

// Release commands and canaries may take time. Recheck the region and
// reserve a surviving Machine before any removal that depends on it.
func (md *machineDeployment) checkGroupRemoval(ctx context.Context, diff ProcessGroupsDiff) (*removalLease, error) {
	if len(diff.machinesToRemove) == 0 || md.restartOnly || md.stageGroupChange {
		return nil, nil
	}
	region := flag.NormalizeRegion(md.appConfig.PrimaryRegion)
	if md.updateOnly || len(diff.groupsNeedingMachines) == 0 || ctx.Value(deploycontext.IsFirstLaunchKey) == true ||
		len(region) != 3 || region == "any" || region == "usa" {
		return nil, nil
	}

	md.inventoryRegions = nil
	md.volumeRegions = nil
	deprecated, err := md.checkRegion(ctx, region, true)
	if ctx.Err() != nil || (err == nil && !deprecated) {
		return nil, ctx.Err()
	}
	var candidates []string
	for id, current := range md.retainedMachines {
		if current == region {
			candidates = append(candidates, id)
		}
	}
	for _, lm := range md.machineSet.GetMachines() {
		if m := lm.Machine(); m.Region == region && persistentMachine(m) && diff.groupsToRemove[m.ProcessGroup()] == 0 {
			candidates = append(candidates, m.ID)
		}
	}
	scoped := requestauth.WithOrganizations(ctx, uint64(md.app.Organization.InternalNumericID))
	survivor, cause := md.leaseRemovalSurvivor(scoped, diff.machinesToRemove[0].Machine(), candidates, func(m *fly.Machine) (bool, error) {
		return persistentMachine(m) && m.Region == region, checkStagedGroup(m)
	})
	if survivor != nil {
		return survivor, nil
	}
	if ctx.Err() != nil {
		return nil, errors.Join(ctx.Err(), cause)
	}
	if err == nil {
		err = groupRemovalError(ctx, region)
	}

	// The CLI uses the first suggestion, even if a lease error supplies
	// an empty one. Keep specific recovery steps for an interrupted stage.
	if flyerr.GetErrorSuggestion(cause) != "" {
		return nil, errors.Join(cause, err)
	}

	return nil, errors.Join(err, cause)
}

func (md *machineDeployment) leaseSpotPeer(ctx context.Context, old *fly.Machine, region string, knownDeprecated bool) (*removalLease, error) {
	// A parallel update may itself replace its target. Only consider Machines
	// outside this deploy. Spot eviction ignores leases, even on a healthy host.
	var candidates []string
	for id, r := range md.retainedMachines {
		if r == region && id != old.ID {
			candidates = append(candidates, id)
		}
	}
	peer, cause := md.leaseRemovalSurvivor(ctx, old, candidates, func(m *fly.Machine) (bool, error) {
		return updateOnlySurvivor(m) && m.Region == region && m.Config.Spot == nil, nil
	})
	if peer != nil {
		return peer, nil
	}
	if ctx.Err() != nil {
		return nil, errors.Join(ctx.Err(), cause)
	}

	reason := "the region is deprecated"
	hint := fmt.Sprintf("If this app has a non-Spot Fly Launch Machine in %s, retry the deploy or regenerate its manifest with `--only-machines %s --process-groups %s`. Otherwise, migrate to an open region.", region, old.ID, md.machineProcessGroup(old))
	if !knownDeprecated {
		reason = "could not verify the region"
		hint = "Check `fly platform regions` and retry. " + hint
	}
	err := fmt.Errorf("cannot safely replace Spot Machine %s in %s: %s and deleting it could prevent creating its replacement", old.ID, region, reason)

	return nil, flyerr.WithSuggestion(errors.Join(flyerr.Expected(err), cause), hint)
}

func (md *machineDeployment) fetchRegions(ctx context.Context) *flaps.RegionData {
	scoped := requestauth.WithOrganizations(ctx, uint64(md.app.Organization.InternalNumericID))
	lookup, cancel := context.WithTimeout(fly.WithoutHTTPRetries(scoped), 2*time.Second)
	defer cancel()
	regions, err := md.flapsClient.GetRegions(lookup)
	if err != nil || lookup.Err() != nil {
		return nil
	}

	return regions
}

func findRegion(data *flaps.RegionData, region string) *fly.Region {
	if data != nil {
		for _, r := range data.Regions {
			if r.Code == region {
				return &r
			}
		}
	}

	return nil
}

// An optional warning can be skipped on lookup failure. Before deleting a
// Machine we need either an open region or evidence that a resource stays.
func (md *machineDeployment) checkRegion(ctx context.Context, region string, removing bool) (bool, error) {
	// Bluegreen may already have listed regions to verify missing groups.
	if md.inventoryRegions == nil {
		md.inventoryRegions = md.fetchRegions(ctx)
	}
	match := findRegion(md.inventoryRegions, region)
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

// The first volume is provisioned after the push but before the release.
// Only offer the digest from a build made by this deploy.
func (md *machineDeployment) seedVolumeImageAdvice(ctx context.Context) string {
	if ctx.Err() != nil || env.IsCI() || md.imgPin == "" || md.explicitPin {
		return ""
	}
	if len(md.appVolumes) != 0 || len(md.availableVolumeCounts) != 0 {
		return ""
	}
	if _, ok := flagctx.Lookup(ctx); !ok || flag.GetString(ctx, "from-manifest") != "" ||
		flag.GetString(ctx, "image") != "" || flag.GetString(ctx, "image-label") != "" {
		return ""
	}
	if build := md.appConfig.Build; build != nil && (build.Image != "" || build.Compose != nil) {
		return ""
	}

	// NewMachineDeployment already checked that the pin matches md.img.
	ref, err := reference.ParseNamed(md.imgPin)
	pin, ok := ref.(reference.Canonical)
	if err != nil || !ok || pin.Digest().Algorithm() != digest.SHA256 {
		return ""
	}
	// Match NewDeploymentTag's registry. Bracketed hosts would be shell globs.
	host := reference.Domain(pin)
	if host != viper.GetString(flyctl.ConfigRegistryHost) || strings.HasPrefix(host, "[") {
		return ""
	}
	if reference.Path(pin) != md.app.Name || strings.ContainsAny(md.app.Name, "/._") {
		return ""
	}
	id := strings.TrimPrefix(md.img, pin.Name()+":deployment-")
	if _, err := ulid.ParseStrict(id); err != nil {
		return ""
	}

	return fmt.Sprintf("\nTo reuse this exact build, add `--image %s@%s` to your retry.", pin.Name(), pin.Digest())
}
