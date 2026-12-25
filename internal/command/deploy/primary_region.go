package deploy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/command/deploycontext"
	"github.com/superfly/flyctl/internal/env"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/requestauth"
)

// A deprecated region can still accept creates for an organization with
// resources there, even in another app. Only the create can settle that.
func (md *machineDeployment) checkPrimaryRegion(ctx context.Context) error {
	region := flag.NormalizeRegion(md.appConfig.PrimaryRegion)
	if md.restartOnly || ctx.Value(deploycontext.IsFirstLaunchKey) == true || md.volumeRegions[region] {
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
	if md.retainedMachines.hasPeer("", region) {
		return nil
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
	if err != nil || !deprecated {
		return err
	}
	if removing {
		return groupRemovalError(ctx, region)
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

func groupRemovalError(ctx context.Context, region string) error {
	err := fmt.Errorf("deploy would remove existing Machines before creating new ones in deprecated region %s", region)
	hint := "Keep the old process groups until the new ones are running, or change the primary region. "

	return flyerr.Expected(flyerr.WithSuggestion(err, hint+regionAdvice(ctx)))
}

// The release command and canaries run after preflight. No lease protects
// the Machines we expect to remain when we remove obsolete process groups.
func (md *machineDeployment) checkGroupRemoval(ctx context.Context, diff ProcessGroupsDiff) error {
	if len(diff.machinesToRemove) == 0 || md.restartOnly {
		return nil
	}
	region := flag.NormalizeRegion(md.appConfig.PrimaryRegion)
	if md.updateOnly {
		if !slices.ContainsFunc(diff.machinesToRemove, func(m machine.LeasableMachine) bool {
			return mayBePersistent(m.Machine())
		}) {
			return nil
		}
		region = "" // A surviving managed Machine in any region is enough.
	} else if len(diff.groupsNeedingMachines) == 0 || ctx.Value(deploycontext.IsFirstLaunchKey) == true ||
		len(region) != 3 || region == "any" || region == "usa" {
		return nil
	}

	md.beginReplacementBatch(nil)
	var err error
	if !md.updateOnly {
		var deprecated bool
		deprecated, err = md.checkRegion(ctx, region, true)
		if ctx.Err() != nil || (err == nil && !deprecated) {
			return ctx.Err()
		}
	}
	peers := md.replacements.peers
	for _, lm := range md.machineSet.GetMachines() {
		if m := lm.Machine(); diff.groupsToRemove[m.ProcessGroup()] == 0 {
			peers.recordUnleased(m)
		}
	}
	if md.confirmPeer(ctx, peers, "", region) || ctx.Err() != nil {
		return ctx.Err()
	}
	if md.updateOnly {
		return flyerr.WithSuggestion(errors.New("--update-only could not confirm a persistent Fly Launch Machine would remain after removing obsolete groups"),
			"Check `fly status` and deploy the new group first with `fly deploy --process-groups NEW_GROUP`.")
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
	if removing {
		md.replacements.regions.Do(func() {
			md.loadRegions(ctx)
			if md.inventoryRegions == nil {
				md.replacements.regionCause = context.Cause(ctx)
			}
		})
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
	md.replacements.volumes.Do(func() {
		if md.volumeRegions != nil {
			return
		}
		scoped := requestauth.WithOrganizations(ctx, uint64(md.app.Organization.InternalNumericID))
		lookup, cancel := context.WithTimeout(fly.WithoutHTTPRetries(scoped), 2*time.Second)
		defer cancel()
		if volumes, err := md.flapsClient.GetVolumes(lookup, md.app.Name); err == nil {
			md.volumeRegions = createdVolumeRegions(volumes)
		} else {
			md.replacements.volumeCause = context.Cause(ctx)
		}
	})

	return md.volumeRegions[region]
}

const replacementRegionAdvice = "Changing `--primary-region` won't move existing Machines. Check `fly status`. If another Machine stays in this region, retry after its update finishes. Otherwise choose a destination with `fly platform regions` and migrate the affected Machines and volumes."

type retainedMachine struct {
	region string
	verify bool
}

type regionalPeers map[string]retainedMachine

func (peers regionalPeers) record(m *fly.Machine) {
	if persistentMachine(m) {
		peers[m.ID] = retainedMachine{region: m.Region}
	}
}

func (peers regionalPeers) recordUnleased(m *fly.Machine) {
	if persistentMachine(m) {
		peers[m.ID] = retainedMachine{region: m.Region, verify: true}
	}
}

func (peers regionalPeers) hasPeer(target, region string) bool {
	for id, peer := range peers {
		if id != target && !peer.verify && peer.region == region {
			return true
		}
	}

	return false
}

func (md *machineDeployment) retainMachineRegion(m *fly.Machine) {
	if md.retainedMachines == nil {
		md.retainedMachines = make(regionalPeers)
	}
	md.retainedMachines.record(m)
}

// Only the Machines excluded from updates and successful group launches
// qualify. Reconcile those IDs before each batch, including recovery.
func (md *machineDeployment) refreshRetainedMachines(live map[string]*fly.Machine) {
	for id, peer := range md.retainedMachines {
		if m := live[id]; m != nil {
			md.retainedMachines[id] = retainedMachine{}
			md.retainedMachines.recordUnleased(m)
		} else {
			peer.verify = true
			md.retainedMachines[id] = peer
		}
	}
}

// Bound all peer reads together. An unleased Machine may have disappeared
// even if it was present in the list at the beginning of the batch.
func (md *machineDeployment) confirmPeer(ctx context.Context, peers regionalPeers, target, region string) bool {
	scoped := requestauth.WithOrganizations(ctx, uint64(md.app.Organization.InternalNumericID))
	lookup, cancel := context.WithTimeout(fly.WithoutHTTPRetries(scoped), 2*time.Second)
	defer cancel()

	return peers.confirm(lookup, md, target, region) || md.retainedMachines.confirm(lookup, md, target, region)
}

func (peers regionalPeers) confirm(ctx context.Context, md *machineDeployment, target, region string) bool {
	for id, peer := range peers {
		if id == target || !peer.verify || region != "" && peer.region != region {
			continue
		}
		if ctx.Err() != nil {
			return false
		}
		m, err := md.flapsClient.Get(ctx, md.app.Name, id)
		if err != nil || ctx.Err() != nil || !persistentMachine(m) || m.ID != id {
			continue
		}
		if region == "" && m.IsFlyAppsPlatform() && !m.IsFlyAppsReleaseCommand() && !m.IsFlyAppsConsole() ||
			region != "" && m.Region == region {
			return true
		}
	}

	return false
}

func canCreateFirst(current, desired *fly.MachineConfig) bool {
	return len(current.Mounts) == 0 && len(desired.Mounts) == 0 && desired.Spot == nil
}

// Only a serial worker can rely on the leases of its pending updates.
// The batch shares completed results across workers.
type serialPeersKey struct{}

func withSerialPeers(ctx context.Context, entries []*machineUpdateEntry) context.Context {
	if len(entries) < 2 {
		return ctx
	}
	peers := make(regionalPeers)
	for _, e := range entries {
		if e.leasableMachine.HasLease() {
			peers.record(e.leasableMachine.Machine())
		}
	}

	return context.WithValue(ctx, serialPeersKey{}, peers)
}

func serialPeers(ctx context.Context) regionalPeers {
	peers, _ := ctx.Value(serialPeersKey{}).(regionalPeers)

	return peers
}

// Workers share inventory lookups within one attempt. After they join, a
// fresh batch can retry interrupted reads and refresh volume inventory.
type replacementBatch struct {
	regions, volumes         sync.Once
	regionCause, volumeCause error
	mu                       sync.Mutex
	peers                    regionalPeers
}

func (md *machineDeployment) beginReplacementBatch(live map[string]*fly.Machine) {
	md.refreshRetainedMachines(live)
	md.volumeRegions = nil
	md.replacements = replacementBatch{peers: make(regionalPeers)}
}

// The caller holds a lease. Even if an update fails, this Machine stays
// until its replacement exists. Never count another destroy-first plan.
func (md *machineDeployment) recordCreateFirst(m *fly.Machine, desired *fly.MachineConfig) {
	if persistentMachine(m) && m.Region != "" && desired != nil && !desired.AutoDestroy && canCreateFirst(m.Config, desired) {
		md.replacements.peers[m.ID] = retainedMachine{region: m.Region}
	}
}

// Switch identities before DELETE, including when its response is lost.
// The replacement can lose its lease before a sibling checks it.
func (b *replacementBatch) cutover(originalID string, next *fly.Machine) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.peers[originalID]; ok {
		delete(b.peers, originalID)
		b.peers.recordUnleased(next)
	}
}

// A successful in-place update keeps its lease through the batch. A new
// Machine can lose its lease before another worker needs it.
func (b *replacementBatch) completed(ctx context.Context, previous, current *fly.Machine, leased bool) {
	if previous != nil {
		delete(serialPeers(ctx), previous.ID)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.peers == nil {
		return
	}
	if previous != nil {
		delete(b.peers, previous.ID)
	}
	if leased && previous != nil && current != nil && previous.ID == current.ID {
		b.peers.record(current)
	} else {
		b.peers.recordUnleased(current)
	}
}

// Never hold the lock across an API call.
func (b *replacementBatch) snapshot(serial regionalPeers) regionalPeers {
	b.mu.Lock()
	peers := maps.Clone(b.peers)
	b.mu.Unlock()
	if len(peers) == 0 {
		return serial
	}
	maps.Copy(peers, serial)

	return peers
}

func (md *machineDeployment) checkReplacementRegion(ctx context.Context, id, region string) error {
	if md.restartOnly || ctx.Value(deploycontext.IsFirstLaunchKey) == true || region == "" {
		return ctx.Err()
	}
	peers := md.replacements.snapshot(serialPeers(ctx))
	if peers.hasPeer(id, region) || md.retainedMachines.hasPeer(id, region) {
		return ctx.Err()
	}
	deprecated, err := md.checkRegion(ctx, region, true)
	if ctx.Err() != nil || (err == nil && !deprecated) {
		return ctx.Err()
	}
	// A parallel update may have completed during the inventory reads.
	peers = md.replacements.snapshot(serialPeers(ctx))
	if peers.hasPeer(id, region) || md.confirmPeer(ctx, peers, id, region) || ctx.Err() != nil {
		return ctx.Err()
	}
	// Both Once calls completed. Another group can cancel a shared lookup
	// and finish after us. Preserve its error so recovery makes the same
	// retry decision whichever group finishes first.
	if cause := errors.Join(md.replacements.regionCause, md.replacements.volumeCause); cause != nil {
		return fmt.Errorf("could not verify whether region %s accepts new Machines: %w", region, cause)
	}
	if err != nil {
		return &unrecoverableError{err: err}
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
