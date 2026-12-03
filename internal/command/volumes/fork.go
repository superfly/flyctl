package volumes

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/validation"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

func newFork() *cobra.Command {
	const (
		short = "Fork the specified volume"

		long = `Create a new Fly Volume that is an independent copy of an existing one, for
backup, testing or experiments, without changing the original. The new
volume gets the source volume's name unless you pass ` + "`--name`" + `, and isn't
attached to any machine. With no volume ID, you pick a volume of the app
from a list in a terminal; without a terminal, the ID is required. The app
comes from ` + "`--app`" + `, ` + "`FLY_APP`" + ` or fly.toml, even when you pass a volume ID.

A volume on an unreachable host can't be forked; create a new volume from
a snapshot with ` + "`fly volumes create --snapshot-id`" + ` instead.`

		usage = "fork <volume id>"
	)

	cmd := command.New(usage, short, long, runFork,
		command.RequireSession,
		command.RequireAppName,
	)

	cmd.Args = validation.SelectorArgs("volume ID", cobra.MaximumNArgs(1))

	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.String{
			Name:        "name",
			Shorthand:   "n",
			Description: "The name of the new volume",
		},
		flag.Bool{
			Name:        "require-unique-zone",
			Description: "Place the volume in a separate hardware zone from existing volumes. This is the default.",
			Default:     true,
		},
		flag.Bool{
			Name:        "unique-zone-app-wide",
			Description: "Checks all volumes in app for unique zone handling, instead of only volumes with the same name (which is the default)",
			Default:     false,
		},
		flag.String{
			Name:        "region",
			Shorthand:   "r",
			Description: "The target region. By default, the new volume will be created in the source volume's region.",
		},
		flag.VMSizeFlags,
	)

	flag.Add(cmd, flag.JSONOutput())

	return cmd
}

func runFork(ctx context.Context) error {
	var (
		cfg     = config.FromContext(ctx)
		appName = appconfig.NameFromContext(ctx)
		volID   = flag.FirstArg(ctx)
	)

	flapsClient := flapsutil.ClientFromContext(ctx)

	var (
		vol *fly.Volume
		err error
	)
	if volID == "" {
		if _, err = flapsClient.GetApp(ctx, appName); err != nil {
			return err
		}
		vol, err = selectVolume(ctx, flapsClient, appName)
		if err != nil {
			return err
		}
	} else {
		vol, err = flapsClient.GetVolume(ctx, appName, volID)
		if err != nil {
			return fmt.Errorf("failed to get volume: %w", err)
		}
	}

	name := vol.Name
	if flag.IsSpecified(ctx, "name") {
		name = flag.GetString(ctx, "name")
	}

	region := flag.GetString(ctx, "region")

	// A volume lives on a single host, so if that host is unavailable the volume
	// can't be forked. Report this directly and suggest restoring from a snapshot
	// as an alternative.
	if vol.HostStatus != string(fly.HostStatusOk) {
		return fmt.Errorf(
			"can't fork volume %s: it's on a host that is currently unavailable or unreachable (host status: %q).\n"+
				"If the host doesn't recover, you can create a new volume from a recent snapshot instead:\n"+
				"  fly volume snapshots list %s -a %s\n"+
				"  fly volume create %s --snapshot-id <snapshot id> -a %s",
			vol.ID, vol.HostStatus,
			vol.ID, appName,
			name, appName,
		)
	}

	var attachedMachineImage string
	var attachedMachineGuest *fly.MachineGuest
	if vol.AttachedMachine != nil {
		m, err := flapsClient.Get(ctx, appName, *vol.AttachedMachine)
		if err != nil {
			return err
		}
		// Guard against a nil config (e.g. the machine's host went unhealthy
		// between fetching the volume and the machine) so we never panic here.
		if m.Config != nil {
			attachedMachineGuest = m.Config.Guest
		}
		attachedMachineImage = m.FullImageRef()
	}

	computeRequirements, err := flag.GetMachineGuest(ctx, attachedMachineGuest)
	if err != nil {
		return err
	}

	input := fly.CreateVolumeRequest{
		Name:                name,
		RequireUniqueZone:   new(flag.GetBool(ctx, "require-unique-zone")),
		UniqueZoneAppWide:   new(flag.GetBool(ctx, "unique-zone-app-wide")),
		SourceVolumeID:      &vol.ID,
		ComputeRequirements: computeRequirements,
		ComputeImage:        attachedMachineImage,
		Region:              region,
	}

	volume, err := flapsClient.CreateVolume(ctx, appName, input)
	if err != nil {
		return fmt.Errorf("failed to fork volume: %w", err)
	}

	out := iostreams.FromContext(ctx).Out

	if cfg.JSONOutput {
		return render.JSON(out, volume)
	}

	if err := printVolume(out, volume, appName); err != nil {
		return err
	}

	return nil
}
