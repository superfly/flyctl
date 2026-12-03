package snapshots

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/olekukonko/tablewriter"
	"github.com/olekukonko/tablewriter/tw"
	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/validation"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

func newList() *cobra.Command {
	const (
		long = `List the snapshots of a Fly Volume, oldest first, with each snapshot's ID,
status, size and creation time. Unless ` + "`--app`" + `, ` + "`FLY_APP`" + ` or fly.toml sets
the app, it's looked up from the volume ID. Use a snapshot ID with
` + "`fly volumes create --snapshot-id`" + ` to restore it to a new volume.`
		short = "List snapshots"

		usage = "list <volume id>"
	)

	cmd := command.New(usage, short, long, runList,
		command.RequireSession,
		command.LoadAppNameIfPresent,
	)

	cmd.Aliases = []string{"ls"}

	cmd.Args = validation.SelectorArgs("volume ID", cobra.ExactArgs(1))

	flag.Add(cmd, flag.App(), flag.JSONOutput())

	return cmd
}

func timeToString(t time.Time) string {
	if t.IsZero() {
		return ""
	}

	return humanize.Time(t)
}

func runList(ctx context.Context) error {
	var (
		io     = iostreams.FromContext(ctx)
		cfg    = config.FromContext(ctx)
		client = flyutil.ClientFromContext(ctx)
	)

	volID := flag.FirstArg(ctx)

	appName := appconfig.NameFromContext(ctx)
	if appName == "" {
		n, err := client.GetAppNameFromVolume(ctx, volID)
		if err != nil {
			return fmt.Errorf("failed getting app name from volume: %w", err)
		}
		appName = *n
	}

	flapsClient := flapsutil.ClientFromContext(ctx)

	snapshots, err := flapsClient.GetVolumeSnapshots(ctx, appName, volID)
	if err != nil {
		return fmt.Errorf("failed retrieving snapshots: %w", err)
	}

	// sort snapshots from oldest to newest
	sort.Slice(snapshots, func(i, j int) bool {
		return snapshots[i].CreatedAt.Before(snapshots[j].CreatedAt)
	})

	if cfg.JSONOutput {
		return render.JSON(io.Out, snapshots)
	}

	if len(snapshots) == 0 {
		fmt.Fprintf(io.ErrOut, "No snapshots available for volume %s\n", volID)

		return nil
	}

	rows := make([][]string, 0, len(snapshots))
	var totalStoredSize uint64
	for _, snapshot := range snapshots {
		id := snapshot.ID
		if id == "" {
			id = "(pending)"
		}

		retentionDays := ""
		if snapshot.RetentionDays != nil {
			retentionDays = strconv.Itoa(*snapshot.RetentionDays)
		}

		storedSize := humanize.IBytes(uint64(snapshot.Size))
		volSize := humanize.IBytes(uint64(snapshot.VolumeSize))
		totalStoredSize += uint64(snapshot.Size)

		rows = append(rows, []string{
			id,
			snapshot.Status,
			storedSize,
			volSize,
			timeToString(snapshot.CreatedAt),
			retentionDays,
		})
	}

	table := render.NewTable(io.Out, "Snapshots", rows, "ID", "Status", "Stored Size", "Vol Size", "Created At", "Retention Days")
	table.Options(tablewriter.WithRowAlignmentConfig(tw.CellAlignment{
		PerColumn: []tw.Align{
			tw.AlignDefault, // ID
			tw.AlignDefault, // Status
			tw.AlignRight,   // Stored Size
			tw.AlignRight,   // Vol Size
			tw.AlignDefault, // Created At
			tw.AlignRight,   // Retention Days
		},
	}))
	table.Render() //nolint:errcheck

	fmt.Fprintf(io.Out, "\nTotal stored size: %s\n", humanize.IBytes(totalStoredSize))

	return nil
}
