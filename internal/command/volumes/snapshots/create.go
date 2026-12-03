package snapshots

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/validation"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
)

func newCreate() *cobra.Command {
	const (
		short = "Create a volume snapshot"
		long  = `Request an on-demand snapshot of a Fly Volume. The command returns once the
snapshot is scheduled, not when it's complete; check progress with
` + "`fly volumes snapshots list`" + `. Unless ` + "`--app`" + `, ` + "`FLY_APP`" + ` or fly.toml sets
the app, it's looked up from the volume ID.`
		usage = "create <volume id>"
	)

	cmd := command.New(usage, short, long, create,
		command.RequireSession,
		command.LoadAppNameIfPresent,
	)

	cmd.Args = validation.SelectorArgs("volume ID", cobra.ExactArgs(1))

	flag.Add(cmd, flag.App(), flag.JSONOutput())

	return cmd
}

func create(ctx context.Context) error {
	client := flyutil.ClientFromContext(ctx)
	volumeId := flag.FirstArg(ctx)
	appName := appconfig.NameFromContext(ctx)

	if appName == "" {
		n, err := client.GetAppNameFromVolume(ctx, volumeId)
		if err != nil {
			return err
		}
		appName = *n
	}

	flapsClient := flapsutil.ClientFromContext(ctx)

	err := flapsClient.CreateVolumeSnapshot(ctx, appName, volumeId)
	if err != nil {
		return err
	}

	fmt.Printf("Scheduled to snapshot volume %s\n", volumeId)

	return nil
}
