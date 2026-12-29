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

// clusterArgHelp ends the help of every command that takes a cluster ID.
const clusterArgHelp = `

With no cluster ID, you pick an organization (unless FLY_ORG is set) and a
cluster from lists in a terminal; without a terminal, or with --json, the
cluster ID is required. Not available for v1 clusters.`

// v2Runner finds the cluster a command names and hands its ID to run. check
// runs before any lookup. name is the command, such as "roles create".
func v2Runner(name string, check func(context.Context) error, run func(context.Context, string) error) command.Runner {
	return func(ctx context.Context) error {
		clusterID := flag.FirstArg(ctx)
		if config.FromContext(ctx).JSONOutput && clusterID == "" {
			return prompt.NonInteractiveError("CLUSTER_ID must be specified when using --json")
		}
		if err := check(ctx); err != nil {
			return err
		}
		cluster, _, err := ClusterFromArgOrSelect(ctx, clusterID, "")
		if err != nil {
			return err
		}
		if cluster.Version == mpg.VersionV1 {
			return fmt.Errorf("'fly mpg %s' is not supported for v1 clusters; migrate the cluster to v2 first", name)
		}

		return run(ctx, cluster.Id)
	}
}

// requireFlags is the check of a command that asks for the named flags in a
// terminal.
func requireFlags(names ...string) func(context.Context) error {
	return func(ctx context.Context) error {
		return cmdv2.CheckRequiredFlags(ctx, names...)
	}
}

var (
	runRolesCreate       = v2Runner("roles create", requireFlags("role"), cmdv2.RunRolesCreate)
	runRolesDelete       = v2Runner("roles delete", requireFlags("role"), cmdv2.RunRolesDelete)
	runRolesAddMember    = v2Runner("roles add-member", requireFlags("role", "member"), cmdv2.RunRolesAddMember)
	runRolesRemoveMember = v2Runner("roles remove-member", requireFlags("role", "member"), cmdv2.RunRolesRemoveMember)
)

func newRolesCreate() *cobra.Command {
	const (
		long = `Create a group role in a Managed Postgres cluster. A group role holds access
that all its members share: give it access with fly mpg roles grant, and add
users to it with fly mpg roles add-member. The name is made of lowercase
letters, digits, - and _, starts and ends with a letter or a digit, and has
at most 63 characters. Pass --role, or enter the name when asked in a
terminal. Without a terminal, or with --json, --role is required.` + clusterArgHelp
		short   = "Create a group role in a Managed Postgres cluster"
		usage   = "create <CLUSTER_ID>"
		example = `  fly mpg roles create <CLUSTER_ID> --role analytics`
	)

	cmd := command.New(usage, short, long, runRolesCreate,
		command.RequireSession,
		requireMacaroonToken,
	)

	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = example

	flag.Add(cmd,
		flag.String{
			Name:        "role",
			Description: "The name of the new group role",
		},
		flag.YesNoop(),
		flag.JSONOutput(),
	)

	return cmd
}

func newRolesDelete() *cobra.Command {
	const (
		long = `Delete a group role from a Managed Postgres cluster. Its members stay, and
lose the access the role gave them. The access the role was given is removed
with it, so there's nothing to revoke first. A role that owns objects can't
be deleted until they are reassigned or dropped. You're asked to confirm
unless you pass --yes. Pass --role, named exactly as in Postgres, or pick the
role from a list in a terminal. Without a terminal, or with --json, --role
and --yes are required.` + clusterArgHelp
		short   = "Delete a group role from a Managed Postgres cluster"
		usage   = "delete <CLUSTER_ID>"
		example = `  fly mpg roles delete <CLUSTER_ID> --role analytics --yes`
	)

	cmd := command.New(usage, short, long, runRolesDelete,
		command.RequireSession,
		requireMacaroonToken,
	)

	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Aliases = []string{"rm", "del"}
	cmd.Example = example

	flag.Add(cmd,
		flag.String{
			Name:        "role",
			Description: "The group role to delete, named exactly as in Postgres",
		},
		flag.Yes(),
		flag.JSONOutput(),
	)

	return cmd
}

func newRolesAddMember() *cobra.Command {
	const (
		long = `Add a user or another group role to a group role in a Managed Postgres
cluster. The member gets the access the role has, now and later. Adding a
member that is already in the role changes nothing. Pass --role and --member,
named exactly as in Postgres, or pick them from lists in a terminal. Without
a terminal, or with --json, both are required.` + clusterArgHelp
		short   = "Add a member to a group role in a Managed Postgres cluster"
		usage   = "add-member <CLUSTER_ID>"
		example = `  fly mpg roles add-member <CLUSTER_ID> --role analytics --member alice`
	)

	cmd := command.New(usage, short, long, runRolesAddMember,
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
		flag.String{
			Name:        "member",
			Description: "The user or group role to add",
		},
		flag.YesNoop(),
		flag.JSONOutput(),
	)

	return cmd
}

func newRolesRemoveMember() *cobra.Command {
	const (
		long = `Remove a user or a group role from a group role in a Managed Postgres
cluster. The member loses the access the role gave it. You're asked to
confirm unless you pass --yes. Pass --role and --member, named exactly as in
Postgres, or pick them from lists in a terminal. Without a terminal, or with
--json, --role, --member and --yes are required.` + clusterArgHelp
		short   = "Remove a member from a group role in a Managed Postgres cluster"
		usage   = "remove-member <CLUSTER_ID>"
		example = `  fly mpg roles remove-member <CLUSTER_ID> --role analytics --member alice --yes`
	)

	cmd := command.New(usage, short, long, runRolesRemoveMember,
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
		flag.String{
			Name:        "member",
			Description: "The user or group role to remove",
		},
		flag.Yes(),
		flag.JSONOutput(),
	)

	return cmd
}
