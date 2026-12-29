package volumes

import (
	"context"
	"fmt"
	"github.com/superfly/flyctl/internal/tracing"

	"github.com/spf13/cobra"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/deploy"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/future"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/requestauth"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

func newCreate() *cobra.Command {
	const (
		short = "Create a new volume for an app"
		long  = `Create a Fly Volume for the app from ` + "`--app`" + `, ` + "`FLY_APP`" + ` or fly.toml. The
volume name is required. The region comes from ` + "`--region`" + ` or ` + "`FLY_REGION`" + `;
with neither, you pick one in a terminal, and without a terminal a region is
required. By default the volume is 1GB, encrypted, and keeps snapshots for 5
days.

If the app has no other volume with this name, fly warns that each volume
lives on a single host and asks you to confirm. Pass ` + "`--yes`" + ` to skip
the prompt; it's required without a terminal. ` + "`--count`" + ` creates
several volumes with the same name, without the prompt.

Learn how to add a volume to your app:
https://docs.fly.io/launch/volume-storage`
		usage = "create <volume name>"
	)

	cmd := command.New(usage, short, long, runCreate,
		command.RequireSession,
		command.RequireAppName,
	)
	cmd.Args = cobra.ExactArgs(1)

	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.Region(),
		flag.Int{
			Name:        "size",
			Shorthand:   "s",
			Default:     deploy.DefaultVolumeInitialSizeGB,
			Description: "The size of volume in gigabytes",
		},
		flag.Int{
			Name:        "snapshot-retention",
			Default:     5,
			Description: "Snapshot retention in days",
		},
		flag.Bool{
			Name:        "scheduled-snapshots",
			Description: "Enable scheduled automatic snapshots",
			Default:     true,
		},
		flag.Bool{
			Name:        "no-encryption",
			Description: "Do not encrypt the volume contents. Volume contents are encrypted by default.",
			Default:     false,
		},
		flag.Bool{
			Name:        "require-unique-zone",
			Description: "Place the volume in a separate hardware zone from existing volumes to help ensure availability",
			Default:     true,
		},
		flag.Bool{
			Name:        "unique-zone-app-wide",
			Description: "Checks all volumes in app for unique zone handling, instead of only volumes with the same name (which is the default)",
			Default:     false,
		},
		flag.String{
			Name:        "snapshot-id",
			Description: "Create the volume from the specified snapshot",
		},
		flag.String{
			Name:        "fs-type",
			Description: "Filesystem of this volume. It must be either ext4 or raw. Default is ext4.",
			Hidden:      true,
			Default:     "ext4",
		},
		flag.Yes(),
		flag.Int{
			Name:        "count",
			Shorthand:   "n",
			Default:     1,
			Description: "The number of volumes to create",
		},
		flag.VMSizeFlags,
	)

	flag.Add(cmd, flag.JSONOutput())

	return cmd
}

func runCreate(ctx context.Context) error {
	var (
		cfg = config.FromContext(ctx)

		volumeName = flag.FirstArg(ctx)
		appName    = appconfig.NameFromContext(ctx)
		count      = flag.GetInt(ctx, "count")
	)

	flapsClient := flapsutil.ClientFromContext(ctx)

	// pre-fetch platform regions from API in background
	prompt.PlatformRegions(ctx)

	// fetch the app's organization in the background while we prompt for confirmation
	orgFuture := future.Spawn(func() (*uiex.Organization, error) {
		app, err := flapsClient.GetApp(ctx, appName)
		if err != nil {
			return nil, err
		}

		return tracing.WorkflowStepWithCode(ctx, "lookup_organization", tracing.WorkflowErrorOrganizationLookup, func(ctx context.Context) (*uiex.Organization, error) { return uiexutil.AppOrganization(ctx, app) })
	})

	if confirm, err := tracing.WorkflowStepWithCode(ctx, "confirm_volume", tracing.WorkflowErrorPrompt, func(ctx context.Context) (bool, error) { return confirmVolumeCreate(ctx, appName) }); err != nil {
		return err
	} else if !confirm {
		return nil
	}

	org, err := orgFuture.Get()
	if err != nil {
		return err
	}

	var region *fly.Region
	if region, err = tracing.WorkflowStepWithCode(ctx, "select_region", tracing.WorkflowErrorRegionSelection, func(ctx context.Context) (*fly.Region, error) {
		return prompt.Region(ctx, !org.PaidPlan, prompt.RegionParams{Message: ""})
	}); err != nil {
		return err
	}

	var snapshotID *string
	if flag.GetString(ctx, "snapshot-id") != "" {
		snapshotID = new(flag.GetString(ctx, "snapshot-id"))
	}

	var fsType *string
	if flag.IsSpecified(ctx, "fs-type") {
		s := flag.GetString(ctx, "fs-type")
		if s != "ext4" && s != "raw" {
			return tracing.WithWorkflowErrorCode(fmt.Errorf(`filesystem %q must be either "ext4" or "raw"`, s), tracing.WorkflowErrorVolumeConfiguration)
		}
		fsType = &s
	}

	computeRequirements, err := flag.GetMachineGuest(ctx, nil)
	if err != nil {
		return tracing.WithWorkflowErrorCode(err, tracing.WorkflowErrorVolumeConfiguration)
	}

	input := fly.CreateVolumeRequest{
		Name:                volumeName,
		Region:              region.Code,
		SizeGb:              new(flag.GetInt(ctx, "size")),
		Encrypted:           new(!flag.GetBool(ctx, "no-encryption")),
		RequireUniqueZone:   new(flag.GetBool(ctx, "require-unique-zone")),
		UniqueZoneAppWide:   new(flag.GetBool(ctx, "unique-zone-app-wide")),
		SnapshotID:          snapshotID,
		ComputeRequirements: computeRequirements,
		SnapshotRetention:   new(flag.GetInt(ctx, "snapshot-retention")),
		FSType:              fsType,
	}

	if flag.IsSpecified(ctx, "scheduled-snapshots") {
		input.AutoBackupEnabled = new(flag.GetBool(ctx, "scheduled-snapshots"))
	}

	ctx = requestauth.WithOrganizations(ctx, org.InternalNumericID)
	stage := "create_volume"
	if snapshotID != nil {
		stage = "create_volume_from_snapshot"
	}
	out := iostreams.FromContext(ctx).Out
	for range count {
		volume, err := tracing.WorkflowStep(ctx, stage, func(ctx context.Context) (*fly.Volume, error) { return flapsClient.CreateVolume(ctx, appName, input) })
		if err != nil {
			return err
		}

		if cfg.JSONOutput {
			err = render.JSON(out, volume)
		} else {
			err = printVolume(out, volume, appName)
		}
		if err != nil {
			return err
		}
	}

	return nil
}

func confirmVolumeCreate(ctx context.Context, appName string) (bool, error) {
	volumeName := flag.FirstArg(ctx)

	// If the Yes flag has been supplied we skip the warning entirely, so no
	// need to query for the set of volumes
	if flag.GetYes(ctx) {
		return true, nil
	}

	if flag.GetInt(ctx, "count") > 1 {
		return true, nil
	}

	// If we have more than 0 volumes with this name already, return early
	if matches, err := countVolumesMatchingName(ctx, appName, volumeName); err != nil {
		return false, err
	} else if matches > 0 {
		return true, nil
	}

	io := iostreams.FromContext(ctx)
	colorize := io.ColorScheme()

	const msg = "Warning! Every volume is pinned to a specific physical host. You should create two or more volumes per application to avoid downtime. Learn more at https://docs.fly.io/volumes/overview"
	fmt.Fprintln(io.ErrOut, colorize.Red(msg))

	switch confirmed, err := prompt.Confirm(ctx, "Do you still want to use the volumes feature?"); {
	case err == nil:
		return confirmed, nil
	case prompt.IsNonInteractive(err):
		return false, prompt.NonInteractiveError("--yes flag must be specified when not running interactively")
	default:
		return false, err
	}
}
