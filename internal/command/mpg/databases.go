package mpg

import (
	"context"
	"errors"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/command"
	cmdv1 "github.com/superfly/flyctl/internal/command/mpg/v1"
	cmdv2 "github.com/superfly/flyctl/internal/command/mpg/v2"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/uiex/mpg"
)

func newDatabases() *cobra.Command {
	const (
		short = "Manage databases in a Managed Postgres cluster"
		long  = `List, create and delete databases in a Managed Postgres cluster, and manage
their Postgres extensions with ` + "`fly mpg databases extensions`" + `.`
	)

	cmd := command.New("databases", short, long, nil)
	cmd.Aliases = []string{"database", "db", "dbs"}

	cmd.AddCommand(
		newDatabasesList(),
		newDatabasesCreate(),
		newDatabasesDelete(),
		newExtensions(),
	)

	return cmd
}

func newDatabasesList() *cobra.Command {
	const (
		long = `List the databases in a Managed Postgres cluster by name.

With no cluster ID, you pick an organization (unless FLY_ORG is set) and a
cluster from lists in a terminal; without a terminal, the cluster ID is
required.`
		short = "List databases in a Managed Postgres cluster"
		usage = "list <CLUSTER_ID>"
	)

	cmd := command.New(usage, short, long, runDatabasesList,
		command.RequireSession,
		requireMacaroonToken,
	)
	cmd.Example = `  fly mpg databases list <CLUSTER_ID>
  fly mpg databases list <CLUSTER_ID> --json`

	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Aliases = []string{"ls"}

	flag.Add(cmd, flag.JSONOutput())

	return cmd
}

func runDatabasesList(ctx context.Context) error {
	clusterID := flag.FirstArg(ctx)
	cluster, _, err := ClusterFromArgOrSelect(ctx, clusterID, "")
	if err != nil {
		return err
	}

	if cluster.Version == mpg.VersionV1 {
		return cmdv1.RunDatabasesList(ctx, cluster.Id)
	}

	return cmdv2.RunDatabasesList(ctx, cluster.Id)
}

func newDatabasesCreate() *cobra.Command {
	const (
		long = `Create a database in a Managed Postgres cluster. Pass the name with
--name, or enter it when asked in a terminal; without a terminal, --name
is required.

With no cluster ID, you pick an organization (unless FLY_ORG is set) and a
cluster from lists in a terminal; without a terminal, the cluster ID is
required.

To give an app a connection string for the new database, use
` + "`fly mpg attach --database`" + `.`
		short = "Create a database in a Managed Postgres cluster"
		usage = "create <CLUSTER_ID>"
	)

	cmd := command.New(usage, short, long, runDatabasesCreate,
		command.RequireSession,
		requireMacaroonToken,
	)
	cmd.Example = `  fly mpg databases create <CLUSTER_ID> --name app`

	cmd.Args = cobra.MaximumNArgs(1)

	flag.Add(cmd,
		flag.String{
			Name:        "name",
			Shorthand:   "n",
			Description: "The name of the database",
		},
	)

	return cmd
}

func runDatabasesCreate(ctx context.Context) error {
	clusterID := flag.FirstArg(ctx)
	cluster, _, err := ClusterFromArgOrSelect(ctx, clusterID, "")
	if err != nil {
		return err
	}

	if cluster.Version == mpg.VersionV1 {
		return cmdv1.RunDatabasesCreate(ctx, cluster.Id)
	}

	return cmdv2.RunDatabasesCreate(ctx, cluster.Id)
}

func newDatabasesDelete() *cobra.Command {
	const (
		long = `Delete a database and all its data from a Managed Postgres cluster. This
can't be undone. Open connections to the database are closed, and apps
whose connection string names it stop working.

Pass the name with --name, or pick the database from a list in a terminal.
You're asked to confirm unless you pass --yes. Without a terminal, or with
--json, the cluster ID, --name and --yes are all required.

With no cluster ID, you pick an organization (unless FLY_ORG is set) and a
cluster from lists in a terminal. Not available for v1 clusters.`
		short = "Delete a database from a Managed Postgres cluster"
		usage = "delete [CLUSTER_ID]"
	)

	cmd := command.New(usage, short, long, runDatabasesDelete,
		command.RequireSession,
		requireMacaroonToken,
	)
	cmd.Example = `  fly mpg databases delete <CLUSTER_ID> --name app
  fly mpg databases delete <CLUSTER_ID> --name app --yes --json`

	cmd.Aliases = []string{"remove", "rm", "del"}
	cmd.Args = cobra.MaximumNArgs(1)

	flag.Add(cmd,
		flag.String{
			Name:        "name",
			Shorthand:   "n",
			Description: "The name of the database to delete",
		},
		flag.Yes(),
		flag.JSONOutput(),
	)

	return cmd
}

func runDatabasesDelete(ctx context.Context) error {
	clusterID := flag.FirstArg(ctx)
	if config.FromContext(ctx).JSONOutput && clusterID == "" {
		return prompt.NonInteractiveError("CLUSTER_ID must be specified when using --json")
	}
	cluster, _, err := ClusterFromArgOrSelect(ctx, clusterID, "")
	if err != nil {
		return err
	}

	// The legacy API has no route to delete a database.
	if cluster.Version == mpg.VersionV1 {
		return errors.New("'fly mpg databases delete' is not supported for v1 clusters; migrate the cluster to v2 first")
	}

	return cmdv2.RunDatabasesDelete(ctx, cluster.Id, cluster.Name)
}
