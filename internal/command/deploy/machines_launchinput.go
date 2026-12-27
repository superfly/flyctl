package deploy

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/distribution/reference"
	"github.com/samber/lo"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appsecrets"
	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/terminal"
)

// Compose may spell the deployment tag several ways in one Machine. Bind
// the same digest to each exact spelling, never replacing an explicit digest.
func (md *machineDeployment) imagePins(cfg *fly.MachineConfig) *map[string]string {
	pin := md.imgPin
	if pin == "" {
		pin = md.img // an explicit tag@digest can have mutable service aliases
	}
	_, digest, ok := strings.Cut(pin, "@")
	// Only the release command may ask the API to select the digest.
	// In that case bind its image-backed files to the same selection.
	if md.restartOnly || (!ok && cfg.ProcessGroup() != fly.MachineProcessGroupFlyAppReleaseCommand) {
		return nil
	}

	deployment, _ := reference.ParseNormalizedNamed(md.img)
	pins := make(map[string]string)
	bind := func(name string) {
		if name == "" || strings.Contains(name, "@") {
			return
		}
		if name == md.img || (deployment != nil && matchesComposeImage(deployment, name)) {
			pins[name] = digest
		}
	}
	bindFiles := func(files []*fly.File) {
		for _, f := range files {
			if f != nil && f.ImageConfig != nil {
				bind(*f.ImageConfig)
			}
		}
	}
	if len(cfg.Containers) == 0 {
		bind(cfg.Image)
	}
	bindFiles(cfg.Files)
	for _, c := range cfg.Containers {
		if c != nil {
			bind(c.Image)
			bindFiles(c.Files)
		}
	}
	for _, v := range cfg.Volumes {
		if v != nil {
			bind(v.Image)
		}
	}
	if len(pins) == 0 {
		return nil
	}

	return &pins
}

func (md *machineDeployment) launchInputForRestart(origMachineRaw *fly.Machine) (*fly.LaunchMachineInput, error) {
	// Config is nil when the machine's host isn't reachable.
	if origMachineRaw.Config == nil {
		return nil, fmt.Errorf("can't restart machine %s: its host status is %q; try again later or check `fly machine status %s -a %s`", origMachineRaw.ID, origMachineRaw.HostStatus, origMachineRaw.ID, md.app.Name)
	}

	minvers, err := appsecrets.GetMinvers(md.appConfig.AppName)
	if err != nil {
		return nil, err
	}

	mConfig := machine.CloneConfig(origMachineRaw.Config)
	md.setMachineReleaseData(mConfig)

	return &fly.LaunchMachineInput{
		ID:                origMachineRaw.ID,
		Config:            mConfig,
		Region:            origMachineRaw.Region,
		SkipLaunch:        shouldSkipLaunch(origMachineRaw, mConfig),
		MinSecretsVersion: minvers,
	}, nil
}

func (md *machineDeployment) applyGuestOverrides(config *fly.MachineConfig) {
	if md.overrideCPUs == 0 && md.overrideMemoryMB == 0 {
		return
	}
	guest := fly.MachineGuest{}
	if config.Guest != nil {
		guest = *config.Guest
	}
	if md.overrideCPUs != 0 {
		guest.CPUs = md.overrideCPUs
	}
	if md.overrideMemoryMB != 0 {
		guest.MemoryMB = md.overrideMemoryMB
	}
	config.Guest = &guest
}

func (md *machineDeployment) launchInputForLaunch(processGroup string, inferredGuest *fly.MachineGuest) (*fly.LaunchMachineInput, error) {
	mConfig, err := md.appConfig.ToMachineConfig(processGroup, &fly.MachineConfig{Guest: inferredGuest})
	if err != nil {
		return nil, err
	}

	if mConfig.Guest == nil {
		mConfig.Guest = md.machineGuest
	}

	md.applyGuestOverrides(mConfig)
	mConfig.Image = md.img
	md.setMachineReleaseData(mConfig)
	region := md.appConfig.PrimaryRegion

	if len(mConfig.Mounts) > 0 {
		mount0 := &mConfig.Mounts[0]
		mount0.Volume = mount0.Name
	}

	if hdid := md.appConfig.HostDedicationID; hdid != "" {
		mConfig.Guest.HostDedicationID = hdid
	}

	// Update container image
	if err = md.updateContainerImage(mConfig); err != nil {
		return nil, err
	}

	minvers, err := appsecrets.GetMinvers(md.appConfig.AppName)
	if err != nil {
		return nil, err
	}

	return &fly.LaunchMachineInput{
		Region:            region,
		ImagePins:         md.imagePins(mConfig),
		Config:            mConfig,
		SkipLaunch:        shouldSkipLaunch(nil, mConfig),
		MinSecretsVersion: minvers,
	}, nil
}

func (md *machineDeployment) launchInputForUpdate(origMachineRaw *fly.Machine) (*fly.LaunchMachineInput, error) {
	mID := origMachineRaw.ID
	machineShouldBeReplaced := dedicatedHostIdMismatch(origMachineRaw, md.appConfig)

	oConfig := origMachineRaw.GetConfig()
	if origMachineRaw.HostStatus != fly.HostStatusOk {
		machineShouldBeReplaced = true
	}

	processGroup := oConfig.ProcessGroup()

	mConfig, err := md.appConfig.ToMachineConfig(processGroup, oConfig)
	if err != nil {
		return nil, err
	}
	md.applyGuestOverrides(mConfig)
	mConfig.Image = md.img
	md.setMachineReleaseData(mConfig)

	// Update container image
	if err = md.updateContainerImage(mConfig); err != nil {
		return nil, err
	}

	// Mounts needs special treatment:
	//   * Volumes attached to existings machines can't be swapped by other volumes
	//   * The only allowed in-place operation is to update its destination mount path
	//   * The other option is to force a machine replacement to remove or attach a different volume
	mMounts := mConfig.Mounts
	oMounts := oConfig.Mounts

	if len(oMounts) != 0 {
		var latestExtendThresholdPercent, latestAddSizeGb, latestSizeGbLimit int
		if len(mMounts) > 0 {
			latestExtendThresholdPercent = mMounts[0].ExtendThresholdPercent
			latestAddSizeGb = mMounts[0].AddSizeGb
			latestSizeGbLimit = mMounts[0].SizeGbLimit
		}
		switch {
		case len(mMounts) == 0:
			// The mounts section was removed from fly.toml
			machineShouldBeReplaced = true
		case oMounts[0].Name == "":
			// It's rare but can happen, we don't know the mounted volume name
			// so can't be sure it matches the mounts defined in fly.toml, in this
			// case assume we want to retain existing mount
			mMounts[0] = oMounts[0]
		case mMounts[0].Name != oMounts[0].Name:
			// The expected volume name for the machine and fly.toml are out sync
			// As we can't change the volume for a running machine, the only
			// way is to destroy the current machine and launch a new one with the new volume attached
			mount0 := &mMounts[0]
			terminal.Warnf("Machine %s has volume '%s' attached but fly.toml have a different name: '%s'\n", mID, oMounts[0].Name, mount0.Name)
			mount0.Volume = mount0.Name
			machineShouldBeReplaced = true
		case mMounts[0].Path != oMounts[0].Path:
			// The volume is the same but its mount path changed. Not a big deal.
			terminal.Warnf(
				"Updating the mount path for volume %s on machine %s from %s to %s due to fly.toml [mounts] destination value\n",
				oMounts[0].Volume, mID, oMounts[0].Path, mMounts[0].Path,
			)
			// Copy the volume id over because path is already correct
			mMounts[0].Volume = oMounts[0].Volume
		default:
			// In any other case retain the existing machine mounts
			mMounts[0] = oMounts[0]
		}

		if len(mMounts) > 0 {
			mMounts[0].ExtendThresholdPercent = latestExtendThresholdPercent
			mMounts[0].AddSizeGb = latestAddSizeGb
			mMounts[0].SizeGbLimit = latestSizeGbLimit
		}
	} else if len(mMounts) != 0 {
		// Replace the machine because [mounts] section was added to fly.toml
		// and it is not possible to attach a volume to an existing machine.
		// The volume could be in a different zone than the machine.
		mount0 := &mMounts[0]
		mount0.Volume = mount0.Name
		machineShouldBeReplaced = true
	}

	if origMachineRaw.HostStatus != fly.HostStatusOk && len(oMounts) > 0 && len(mMounts) > 0 && oMounts[0].Volume == mMounts[0].Volume {
		volumeID := oMounts[0].Volume
		terminal.Debugf("Volume-pinned replacement blocked: host_status=%q config_present=%t same_volume=true\n", origMachineRaw.HostStatus, origMachineRaw.Config != nil)
		err := fmt.Errorf("can't replace machine %s: volume %s is pinned to its host (host status %q)", mID, volumeID, origMachineRaw.HostStatus)
		advice := fmt.Sprintf("Check `fly machine status %s -a %s` and retry the deploy when the host status is ok.\n", mID, md.app.Name)
		if origMachineRaw.HostStatus == fly.HostStatusUnreachable {
			advice += "If you can't wait for the host to recover, use a snapshot or an existing fork only if it contains the data you need.\n"
		} else {
			advice = "Fly couldn't determine whether the host is reachable. This may be temporary.\n" + advice
		}
		advice += fmt.Sprintf("Run `fly volumes snapshots list %s -a %s --json` and check `created_at` for snapshots with status `created`.\n"+
			"Restoring a snapshot excludes writes made after it was taken.\n"+
			"If you need newer data or have no usable copy, keep the original Machine and volume and contact Fly Support before replacing either.\n"+
			"An empty volume contains none of the original data.\n"+
			"Volume recovery: https://docs.fly.io/apps/trouble-host-unavailable#apps-with-one-machine-and-an-attached-volume", volumeID, md.app.Name)

		return nil, flyerr.WithSuggestion(err, advice)
	}

	// If this is a standby machine that now has a service, then clear
	// the standbys list.
	if len(mConfig.Services) > 0 && len(mConfig.Standbys) > 0 {
		mConfig.Standbys = nil
		delete(mConfig.Env, "FLY_STANDBY_FOR")
	}

	if hdid := md.appConfig.HostDedicationID; hdid != "" && hdid != machineHostDedicationID(origMachineRaw) {
		if len(oMounts) > 0 && len(mMounts) > 0 {
			// Attempting to rellocate a machine with a volume attached to a different host
			return nil, fmt.Errorf("can't rellocate machine '%s' to dedication id '%s' because it has an attached volume."+
				" Retry after forking the volume with `fly volume fork --host-dedication-id %s %s`", mID, hdid, hdid, mMounts[0].Volume)
		}
		machineShouldBeReplaced = true
		// Set HostDedicationID here for the apps that doesn't have a [[compute]] section in fly.toml
		// but sets it as a top level directive.
		// This also works when top level HDID is different than [compute.host_dedication_id]
		// because a flatten config also overrides the top level directive
		if mConfig.Guest == nil {
			// No existing guest config to inherit (unreachable host + no [[compute]] section)
			mConfig.Guest = &fly.MachineGuest{}
		}
		mConfig.Guest.HostDedicationID = hdid
	}

	minvers, err := appsecrets.GetMinvers(md.appConfig.AppName)
	if err != nil {
		return nil, err
	}

	return &fly.LaunchMachineInput{
		ID:                  mID,
		ImagePins:           md.imagePins(mConfig),
		Region:              origMachineRaw.Region,
		Config:              mConfig,
		SkipLaunch:          shouldSkipLaunch(origMachineRaw, mConfig),
		RequiresReplacement: machineShouldBeReplaced,
		MinSecretsVersion:   minvers,
	}, nil
}

func (md *machineDeployment) setMachineReleaseData(mConfig *fly.MachineConfig) {
	previous := mConfig.Metadata[fly.MachineConfigMetadataKeyFlyReleaseId]
	mConfig.Metadata = lo.Assign(mConfig.Metadata, map[string]string{
		fly.MachineConfigMetadataKeyFlyReleaseId:      md.releaseId,
		fly.MachineConfigMetadataKeyFlyReleaseVersion: strconv.Itoa(md.releaseVersion),
		fly.MachineConfigMetadataKeyFlyctlVersion:     buildinfo.Version().String(),
	})

	if !md.restartOnly {
		delete(mConfig.Metadata, machine.ExplicitImagePinKey)
		if md.explicitPin && mConfig.Image == md.img {
			mConfig.Metadata[machine.ExplicitImagePinKey] = cmp.Or(md.imgPin, md.img)
		}
	}

	// A rolling update or restart copies the previous Machine config.
	// Only a new green launch should carry a launch ID for this release.
	if len(mConfig.Containers) > 0 && previous != md.releaseId {
		delete(mConfig.Metadata, flyctlBGLaunchIDMetadataKey)
		delete(mConfig.Metadata, composeReplacementReleaseKey)
	}

	// These defaults should come from appConfig.ToMachineConfig() and set on launch;
	// leave them here for the moment becase very old machines may not have them
	// and we want to set in case of simple app restarts
	if _, ok := mConfig.Metadata[fly.MachineConfigMetadataKeyFlyPlatformVersion]; !ok {
		mConfig.Metadata[fly.MachineConfigMetadataKeyFlyPlatformVersion] = fly.MachineFlyPlatformVersion2
	}
	if _, ok := mConfig.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup]; !ok {
		mConfig.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup] = fly.MachineProcessGroupApp
	}

	// FIXME: Move this as extra metadata read from a machineDeployment argument
	// It is not clear we have to cleanup the postgres metadata
	if md.app.IsPostgresApp() {
		mConfig.Metadata[fly.MachineConfigMetadataKeyFlyManagedPostgres] = "true"
	} else {
		delete(mConfig.Metadata, fly.MachineConfigMetadataKeyFlyManagedPostgres)
	}

	if md.builderID != "" {
		mConfig.Metadata["fly_builder_id"] = md.builderID
	}
}

// Skip launching currently-stopped or suspended machines if:
// * any services use autoscaling (autostop or autostart).
// * it is a standby machine
func shouldSkipLaunch(origMachineRaw *fly.Machine, mConfig *fly.MachineConfig) bool {
	state := "<not-set>"
	if origMachineRaw != nil {
		state = origMachineRaw.State
	}

	switch {
	case slices.Contains([]string{fly.MachineStateStarted, "starting", "failed"}, state):
		return false
	case len(mConfig.Standbys) > 0:
		return true
	case origMachineRaw == nil:
		return false
	}

	return true
}

// updateContainerImage sets container.Image = mConfig.Image in any container where image == "."
// It also substitutes image_config references of "." in files with the build image.
func (md *machineDeployment) updateContainerImage(mConfig *fly.MachineConfig) error {
	bindFiles := func(files []*fly.File) {
		for i, f := range files {
			if f != nil && f.ImageConfig != nil && *f.ImageConfig == "." {
				// MergedFiles can be shared by the release and app Machines.
				file := *f
				file.ImageConfig = &mConfig.Image
				files[i] = &file
			}
		}
	}
	bindFiles(mConfig.Files)

	for i := range mConfig.Containers {
		if mConfig.Containers[i].Image == "." {
			mConfig.Containers[i].Image = mConfig.Image
		}
		bindFiles(mConfig.Containers[i].Files)
	}

	return nil
}
