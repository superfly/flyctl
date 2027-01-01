package mpg

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/command"
	cmdv2 "github.com/superfly/flyctl/internal/command/mpg/v2"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/uiex/mpg"
)

func newRoles() *cobra.Command {
	const (
		short = "Manage group roles in a Managed Postgres cluster"
		long  = `Create and delete group roles in a Managed Postgres cluster, add and remove
their members, and give them access to databases. A group role holds access
that all its members share. Built-in and system roles aren't listed.`
	)

	cmd := command.New("roles", short, long, nil)
	cmd.Aliases = []string{"role"}

	cmd.AddCommand(
		newRolesList(),
		newRolesMembers(),
		newRolesCreate(),
		newRolesDelete(),
		newRolesAddMember(),
		newRolesRemoveMember(),
		newRolesGrant(),
		newRolesRevoke(),
	)

	return cmd
}

func newRolesList() *cobra.Command {
	const (
		long = `List the group roles in a Managed Postgres cluster, how many members each
has, and the access each was given. ACCESS shows a database, or
database.schema for one schema, with read or read_write. Grants made with SQL
on single tables aren't shown. Built-in and system roles aren't listed.

With no cluster ID, you pick an organization (unless FLY_ORG is set) and a
cluster from lists in a terminal; without a terminal, or with --json, the
cluster ID is required. Not available for v1 clusters.`
		short   = "List group roles in a Managed Postgres cluster"
		usage   = "list <CLUSTER_ID>"
		example = `  fly mpg roles list <CLUSTER_ID>
  fly mpg roles list <CLUSTER_ID> --json`
	)

	cmd := command.New(usage, short, long, runRolesList,
		command.RequireSession,
		requireMacaroonToken,
	)

	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Aliases = []string{"ls"}
	cmd.Example = example

	flag.Add(cmd, flag.JSONOutput())

	return cmd
}

func runRolesList(ctx context.Context) error {
	clusterID := flag.FirstArg(ctx)
	if config.FromContext(ctx).JSONOutput && clusterID == "" {
		return prompt.NonInteractiveError("CLUSTER_ID must be specified when using --json")
	}
	cluster, _, err := ClusterFromArgOrSelect(ctx, clusterID, "")
	if err != nil {
		return err
	}

	if cluster.Version == mpg.VersionV1 {
		return fmt.Errorf("'fly mpg roles list' is not supported for v1 clusters; migrate the cluster to v2 first")
	}

	return cmdv2.RunRolesList(ctx, cluster.Id)
}

func newRolesMembers() *cobra.Command {
	const (
		long = `List the direct members of a group role in a Managed Postgres cluster:
users, other group roles, and built-in roles such as writer. Pass --role,
named exactly as in Postgres, or pick the role from a list in a terminal;
without a terminal, or with --json, --role is required.

With no cluster ID, you pick an organization (unless FLY_ORG is set) and a
cluster from lists in a terminal; without a terminal, or with --json, the
cluster ID is required. Not available for v1 clusters.`
		short   = "List the members of a group role in a Managed Postgres cluster"
		usage   = "members <CLUSTER_ID>"
		example = `  fly mpg roles members <CLUSTER_ID> --role analytics
  fly mpg roles members <CLUSTER_ID> --role analytics --json`
	)

	cmd := command.New(usage, short, long, runRolesMembers,
		command.RequireSession,
		requireMacaroonToken,
	)

	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = example

	flag.Add(cmd,
		flag.String{
			Name:        "role",
			Description: "The group role, named exactly as in Postgres",
		},
		flag.JSONOutput(),
	)

	return cmd
}

func runRolesMembers(ctx context.Context) error {
	clusterID := flag.FirstArg(ctx)
	if config.FromContext(ctx).JSONOutput && clusterID == "" {
		return prompt.NonInteractiveError("CLUSTER_ID must be specified when using --json")
	}
	if err := cmdv2.CheckRequiredFlags(ctx, "role"); err != nil {
		return err
	}
	cluster, _, err := ClusterFromArgOrSelect(ctx, clusterID, "")
	if err != nil {
		return err
	}

	if cluster.Version == mpg.VersionV1 {
		return fmt.Errorf("'fly mpg roles members' is not supported for v1 clusters; migrate the cluster to v2 first")
	}

	return cmdv2.RunRolesMembers(ctx, cluster.Id)
}
