package mpg

import (
	"context"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/command"
	cmdv2 "github.com/superfly/flyctl/internal/command/mpg/v2"
	"github.com/superfly/flyctl/internal/flag"
)

// accessRunner is the runner of grant or revoke for one kind of grantee.
func accessRunner(name string, kind cmdv2.GranteeKind, grant bool, run func(context.Context, string, cmdv2.GranteeKind) error) command.Runner {
	return v2Runner(name,
		func(ctx context.Context) error { return cmdv2.CheckAccessFlags(ctx, kind, grant) },
		func(ctx context.Context, clusterID string) error { return run(ctx, clusterID, kind) },
	)
}

var (
	runRolesGrant  = accessRunner("roles grant", cmdv2.GranteeRole, true, cmdv2.RunAccessGrant)
	runRolesRevoke = accessRunner("roles revoke", cmdv2.GranteeRole, false, cmdv2.RunAccessRevoke)
	runUsersGrant  = accessRunner("users grant", cmdv2.GranteeUser, true, cmdv2.RunAccessGrant)
	runUsersRevoke = accessRunner("users revoke", cmdv2.GranteeUser, false, cmdv2.RunAccessRevoke)
)

// granteeFlag is the flag that names the grantee, the only flag that differs
// between the roles and the users commands.
func granteeFlag(kind cmdv2.GranteeKind) flag.String {
	if kind == cmdv2.GranteeRole {
		return flag.String{Name: string(kind), Description: "The group role, named exactly as in Postgres"}
	}

	return flag.String{Name: string(kind), Shorthand: "u", Description: "The custom user"}
}

func newAccessGrant(kind cmdv2.GranteeKind, run command.Runner, short, long, example string) *cobra.Command {
	cmd := command.New("grant <CLUSTER_ID>", short, long+clusterArgHelp, run,
		command.RequireSession,
		requireMacaroonToken,
	)

	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = example

	flag.Add(cmd,
		granteeFlag(kind),
		flag.String{
			Name:        "database",
			Shorthand:   "d",
			Description: "The database",
		},
		flag.String{
			Name:        "schema",
			Description: "One schema of the database (default: the whole database)",
		},
		flag.String{
			Name:        "level",
			Description: "The access to give: read or read_write",
		},
		flag.YesNoop(),
		flag.JSONOutput(),
	)

	return cmd
}

func newAccessRevoke(kind cmdv2.GranteeKind, run command.Runner, short, long, example string) *cobra.Command {
	cmd := command.New("revoke <CLUSTER_ID>", short, long+clusterArgHelp, run,
		command.RequireSession,
		requireMacaroonToken,
	)

	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = example

	flag.Add(cmd,
		granteeFlag(kind),
		flag.String{
			Name:        "database",
			Shorthand:   "d",
			Description: "The database",
		},
		flag.String{
			Name:        "schema",
			Description: "One schema of the database (default: the whole database)",
		},
		flag.Yes(),
		flag.JSONOutput(),
	)

	return cmd
}

func newRolesGrant() *cobra.Command {
	const (
		long = `Give a group role read or read_write access to a whole database, or to one
schema with --schema, in a Managed Postgres cluster. Every member of the role
gets it. The access covers the tables and sequences that schema_admin owns,
including ones it creates later. Those owned by other roles are skipped.
Running it again with another --level replaces the level. It replaces what
the role had there before, grants made with SQL on the same tables included,
and access to a whole database replaces any access to single schemas of it.
Finer grants stay in SQL. Leave out a flag to pick the value from a list in a
terminal, except --schema: without it the access is to the whole database.
Without a terminal, or with --json, --role, --database and --level are
required.`
		short   = "Give a group role access to a database in a Managed Postgres cluster"
		example = `  fly mpg roles grant <CLUSTER_ID> --role analytics --database app --level read
  fly mpg roles grant <CLUSTER_ID> --role analytics --database app --schema reports --level read_write`
	)

	return newAccessGrant(cmdv2.GranteeRole, runRolesGrant, short, long, example)
}

func newRolesRevoke() *cobra.Command {
	const (
		long = `Remove a group role's access to a whole database, or to one schema with
--schema, in a Managed Postgres cluster. Without --schema, its access to single
schemas of the database goes too. So does what was granted to it with SQL on
the tables and sequences that schema_admin owns. What it has on those owned by
other roles isn't removed. Access it gets from other group roles stays.
You're asked to confirm unless you pass --yes. Leave out --role or --database
to pick from lists in a terminal. Without a terminal, or with --json, --role,
--database and --yes are required.`
		short   = "Remove a group role's access to a database in a Managed Postgres cluster"
		example = `  fly mpg roles revoke <CLUSTER_ID> --role analytics --database app --yes`
	)

	return newAccessRevoke(cmdv2.GranteeRole, runRolesRevoke, short, long, example)
}

func newUsersGrant() *cobra.Command {
	const (
		long = `Give a custom user read or read_write access to a whole database, or to one
schema with --schema, in a Managed Postgres cluster. Only custom users can get
access this way: the other roles already come with theirs. The access covers
the tables and sequences that schema_admin owns, including ones it creates
later. Those owned by other roles are skipped. Running it again with another
--level replaces the level. It replaces what the user had there before, grants
made with SQL on the same tables included, and access to a whole database
replaces any access to single schemas of it. Finer grants stay in SQL. Leave
out a flag to pick the value from a list in a terminal, except --schema:
without it the access is to the whole database. Without a terminal, or with
--json, --username, --database and --level are required.`
		short   = "Give a custom user access to a database in a Managed Postgres cluster"
		example = `  fly mpg users grant <CLUSTER_ID> --username analyst --database app --level read
  fly mpg users grant <CLUSTER_ID> --username analyst --database app --schema reports --level read_write`
	)

	return newAccessGrant(cmdv2.GranteeUser, runUsersGrant, short, long, example)
}

func newUsersRevoke() *cobra.Command {
	const (
		long = `Remove a custom user's access to a whole database, or to one schema with
--schema, in a Managed Postgres cluster. Without --schema, its access to single
schemas of the database goes too. So does what was granted to it with SQL on
the tables and sequences that schema_admin owns. What it has on those owned by
other roles isn't removed. Access it gets from its group roles stays.
You're asked to confirm unless you pass --yes. Leave out --username or
--database to pick from lists in a terminal. Without a terminal, or with
--json, --username, --database and --yes are required.`
		short   = "Remove a custom user's access to a database in a Managed Postgres cluster"
		example = `  fly mpg users revoke <CLUSTER_ID> --username analyst --database app --schema reports --yes`
	)

	return newAccessRevoke(cmdv2.GranteeUser, runUsersRevoke, short, long, example)
}
