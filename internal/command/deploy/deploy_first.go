package deploy

import (
	"context"
	"fmt"

	"github.com/docker/go-units"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/helpers"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/requestauth"
)

func (md *machineDeployment) provisionFirstDeploy(ctx context.Context, ipType string, org string) error {
	if !md.isFirstDeploy || md.restartOnly {
		return nil
	}
	ctx = requestauth.WithOrganizations(ctx, uint64(md.app.Organization.InternalNumericID))
	if err := md.provisionIpsOnFirstDeploy(ctx, ipType, org); err != nil {
		fmt.Fprintf(md.io.ErrOut, "Failed to provision IP addresses. Use `fly ips` commands to remediate it. ERROR: %s", err)
	}
	if err := md.provisionVolumesOnFirstDeploy(ctx); err != nil {
		if isRegionRefusal(ctx, err) {
			err = flyerr.WithSuggestion(err, regionAdvice(ctx)+md.seedVolumeImageAdvice(ctx))
		}
		return fmt.Errorf("failed to provision seed volumes: %w", err)
	}

	return nil
}

func (md *machineDeployment) provisionIpsOnFirstDeploy(ctx context.Context, ipType string, org string) error {
	// Provision only if the app hasn't been deployed and have services defined
	if !md.isFirstDeploy || len(md.appConfig.AllServices()) == 0 || ipType == "none" {
		return nil
	}

	// Do not touch IPs if there are already allocated
	ipRes, err := md.flapsClient.GetIPAssignments(ctx, md.app.Name)
	if err != nil {
		return fmt.Errorf("error detecting ip addresses allocated to %s app: %w", md.app.Name, err)
	}
	if len(ipRes.IPs) > 0 {
		return nil
	}

	switch md.appConfig.DetermineIPType(ipType) {
	case "dedicated":
		hasUdpService := md.appConfig.HasUdpService()

		ipStuffStr := "a dedicated ipv4 address"
		if !hasUdpService {
			ipStuffStr = "dedicated ipv4 and ipv6 addresses"
		}

		confirmDedicatedIp, err := prompt.Confirmf(ctx, "Would you like to allocate %s now?", ipStuffStr)
		if !confirmDedicatedIp || err != nil {
			// allocate-v4 refuses to run without a terminal unless --yes
			// accepts the charge, so say what --yes pays for.
			fmt.Fprintf(md.io.ErrOut, "No IP addresses allocated, so %s is not reachable from the internet yet. Its services need %s:\n", md.app.Name, ipStuffStr)
			if !hasUdpService {
				fmt.Fprintf(md.io.ErrOut, "  fly ips allocate-v6 -a %s\n", md.app.Name)
			}
			fmt.Fprintf(md.io.ErrOut, "  fly ips allocate-v4 --yes -a %s   (a dedicated IPv4 costs $2/mo; --yes accepts the charge)\n", md.app.Name)
		} else {
			v4Dedicated, err := md.flapsClient.AssignIP(ctx, md.app.Name, flaps.AssignIPRequest{
				Type: flaps.IPAssignmentTypeV4,
			})
			if err != nil {
				return err
			}
			fmt.Fprintf(md.io.Out, "Allocated dedicated ipv4: %s\n", *v4Dedicated.IP)

			if !hasUdpService {
				v6Dedicated, err := md.flapsClient.AssignIP(ctx, md.app.Name, flaps.AssignIPRequest{
					Type: flaps.IPAssignmentTypeV6,
				})
				if err != nil {
					return err
				}
				fmt.Fprintf(md.io.Out, "Allocated dedicated ipv6: %s\n", *v6Dedicated.IP)
			}
		}

	case "shared":
		fmt.Fprintf(md.io.Out, "Provisioning ips for %s\n", md.colorize.Bold(md.app.Name))
		v6Addr, err := md.flapsClient.AssignIP(ctx, md.app.Name, flaps.AssignIPRequest{
			Type: flaps.IPAssignmentTypeV6,
		})
		if err != nil {
			return fmt.Errorf("error allocating ipv6 after detecting first deploy and presence of services: %w", err)
		}
		fmt.Fprintf(md.io.Out, "  Dedicated ipv6: %s\n", md.colorize.Purple(*v6Addr.IP))

		v4Shared, err := md.flapsClient.AssignIP(ctx, md.app.Name, flaps.AssignIPRequest{
			Type: flaps.IPAssignmentTypeSharedV4,
		})
		if err != nil {
			return fmt.Errorf("error allocating shared ipv4 after detecting first deploy and presence of services: %w", err)
		}
		fmt.Fprintf(md.io.Out, "  Shared ipv4: %s\n", md.colorize.Purple(*v4Shared.IP))
		fmt.Fprintf(md.io.Out, "  Add a dedicated ipv4 with: %s\n", md.colorize.Purple("fly ips allocate-v4"))

	case "private":
		fmt.Fprintf(md.io.Out, "Provisioning ip address for %s\n", md.colorize.Bold(md.app.Name))
		// Unlike public IPs, private_v6 is organization-scoped and requires
		// org_slug to select the private network for the allocation. Flaps
		// reports the default network as "default" but only resolves it by
		// its empty name, so the app's network name must be normalized.
		v6Addr, err := md.flapsClient.AssignIP(ctx, md.app.Name, flaps.AssignIPRequest{
			Type:         flaps.IPAssignmentTypePrivateV6,
			Organization: org,
			Network:      flapsutil.NetworkName(md.app),
		})
		if err != nil {
			return fmt.Errorf("error allocating ipv6 after detecting first deploy and presence of services: %w", err)
		}
		fmt.Fprintf(md.io.Out, "  Private ipv6: %s\n", *v6Addr.IP)
	}

	fmt.Fprintln(md.io.Out)

	return nil
}

func (md *machineDeployment) provisionVolumesOnFirstDeploy(ctx context.Context) error {
	// Provision only if the app hasn't been deployed and have mounts defined
	if !md.isFirstDeploy || len(md.appConfig.Mounts) == 0 {
		return nil
	}

	// md.setVolumes already counted existent unattached volumes. Reserve those
	// by name and region before creating anything missing.
	existentVolumes := cloneAvailableVolumeCounts(md.availableVolumeCounts)

	// The logic here is to provision one volume per process group that needs it only on the primary region
	for _, groupName := range md.appConfig.ProcessNames() {
		groupConfig, err := md.appConfig.Flatten(groupName)
		if err != nil {
			return err
		}

		mConfig, err := md.appConfig.ToMachineConfig(groupName, nil)
		if err != nil {
			return err
		}
		guest := md.machineGuest
		if mConfig.Guest != nil {
			guest = mConfig.Guest
		}

		for _, m := range groupConfig.Mounts {
			if consumeAvailableVolumeCount(existentVolumes, m.Source, groupConfig.PrimaryRegion, 1) > 0 {
				continue
			}

			var initialSize int
			switch {
			case m.InitialSize != "":
				// Ignore the error because invalid values are caught at config validation time
				initialSize, _ = helpers.ParseSize(m.InitialSize, units.FromHumanSize, units.GB)
			case md.volumeInitialSize > 0:
				initialSize = md.volumeInitialSize
			case guest != nil && guest.GPUKind != "":
				initialSize = DefaultGPUVolumeInitialSizeGB
			default:
				initialSize = DefaultVolumeInitialSizeGB
			}

			fmt.Fprintf(
				md.io.Out,
				"Creating a %d GB volume named '%s' for process group '%s'. "+
					"Use 'fly vol extend' to increase its size\n",
				initialSize, m.Source, groupName,
			)

			input := fly.CreateVolumeRequest{
				Name:                m.Source,
				Region:              groupConfig.PrimaryRegion,
				SizeGb:              new(initialSize),
				Encrypted:           new(true),
				ComputeRequirements: guest,
				ComputeImage:        md.img,
				SnapshotRetention:   m.SnapshotRetention,
				AutoBackupEnabled:   m.ScheduledSnapshots,
			}

			_, err = md.flapsClient.CreateVolume(ctx, md.app.Name, input)
			if err != nil {
				return err
			}

			if md.availableVolumeCounts == nil {
				md.availableVolumeCounts = make(map[string]map[string]int)
			}
			if md.availableVolumeCounts[m.Source] == nil {
				md.availableVolumeCounts[m.Source] = make(map[string]int)
			}
			md.availableVolumeCounts[m.Source][input.Region]++
		}
	}

	return nil
}
