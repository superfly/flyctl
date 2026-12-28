package mpg

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/command"
	cmdv1 "github.com/superfly/flyctl/internal/command/mpg/v1"
	cmdv2 "github.com/superfly/flyctl/internal/command/mpg/v2"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/uiex/mpg"
)

func newRestore() *cobra.Command {
	const (
		long = `Restore a Managed Postgres cluster from a backup or a point in time into a
new cluster, leaving the source cluster unchanged. The restored cluster is
provisioned asynchronously in the same organization and billed separately.

Pass exactly one of --backup-id or --pitr-time. Point-in-time restore is
not available for v1 clusters or clusters on the Developer plan; restore
those from a backup instead. Find backup IDs with
` + "`fly mpg backup list`" + `, adding --all for backups older than 24 hours. The command returns once the restore starts
and prints the new cluster's ID; check on it with ` + "`fly mpg status`" + `.

For v2 clusters, use --region to choose where to restore. The API determines
which regions are available and picks one if you omit --region. The command
prints the new cluster's region. v1 clusters don't support --region.

With no cluster ID, you pick an organization (unless FLY_ORG is set) and a
cluster from lists in a terminal; without a terminal, the cluster ID is
required.`
		short = "Restore a Managed Postgres cluster into a new cluster"
		usage = "restore <CLUSTER_ID>"
	)

	cmd := command.New(usage, short, long, runRestore,
		command.RequireSession,
		requireMacaroonToken,
	)
	cmd.Example = `  fly mpg restore <CLUSTER_ID> --backup-id <BACKUP_ID>
  fly mpg restore <CLUSTER_ID> --pitr-time <RFC3339_TIME> --name my-db-restored
  fly mpg restore <CLUSTER_ID> --backup-id <BACKUP_ID> --region iad`

	cmd.Args = cobra.MaximumNArgs(1)

	flag.Add(cmd,
		flag.Region(),
		flag.String{
			Name:        "backup-id",
			Description: "The backup ID to restore from",
		},
		flag.String{
			Name:        "name",
			Shorthand:   "n",
			Description: "The name of the restored cluster (defaults to a generated name)",
		},
		flag.String{
			Name:        "pitr-time",
			Description: "Restore to a specific point in time (RFC3339, e.g. 2026-06-01T12:00:00Z). Requires the cluster's PITR recovery window to cover this time. Mutually exclusive with --backup-id.",
		},
	)

	return cmd
}

func runRestore(ctx context.Context) error {
	clusterID := flag.FirstArg(ctx)
	backupID := flag.GetString(ctx, "backup-id")
	pitrTime := flag.GetString(ctx, "pitr-time")
	name := flag.GetString(ctx, "name")
	region := flag.GetRegion(ctx)
	if backupID == "" && pitrTime == "" {
		return fmt.Errorf("one of --backup-id or --pitr-time is required")
	}
	if backupID != "" && pitrTime != "" {
		return fmt.Errorf("--backup-id and --pitr-time are mutually exclusive")
	}
	if pitrTime != "" {
		if _, err := time.Parse(time.RFC3339, pitrTime); err != nil {
			return fmt.Errorf("--pitr-time must be an RFC3339 timestamp with an explicit offset (e.g. 2026-06-01T12:00:00Z): %w", err)
		}
	}

	cluster, _, err := ClusterFromArgOrSelect(ctx, clusterID, "")
	if err != nil {
		return err
	}
	if pitrTime != "" && cluster.Version == mpg.VersionV1 {
		return fmt.Errorf("point-in-time restore is not supported for this cluster")
	}
	if region != "" && cluster.Version == mpg.VersionV1 {
		return fmt.Errorf("--region is not supported for this cluster")
	}

	return tracing.WorkflowPhase(ctx, "request_restore", func(ctx context.Context) error {
		if cluster.Version == mpg.VersionV1 {
			return cmdv1.RunRestore(ctx, cluster.Id, backupID, name)
		}

		return cmdv2.RunRestore(ctx, cluster.Id, backupID, name, pitrTime, region)
	})
}
