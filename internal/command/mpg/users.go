package mpg

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/command"
	cmdv1 "github.com/superfly/flyctl/internal/command/mpg/v1"
	cmdv2 "github.com/superfly/flyctl/internal/command/mpg/v2"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/uiex/mpg"
)

func newUsers() *cobra.Command {
	const (
		short = "Manage users in a Managed Postgres cluster"
		long  = `List, create and delete database users in a Managed Postgres cluster,
change their roles, limit custom users to some databases, give custom
users access to databases, and rotate their passwords. Each user has one
role: schema_admin, writer, reader or custom.`
	)

	cmd := command.New("users", short, long, nil)
	cmd.Aliases = []string{"user"}

	cmd.AddCommand(
		newUsersList(),
		newUsersCreate(),
		newUsersSetRole(),
		newUsersSetDatabases(),
		newUsersGrant(),
		newUsersRevoke(),
		newUsersDelete(),
		newUsersRotatePassword(),
	)

	return cmd
}

func newUsersList() *cobra.Command {
	const (
		long = `List the database users in a Managed Postgres cluster with each user's
role, group roles, databases and access. ROLE is - for users without a
built-in role. Their access comes from SQL grants, so DATABASES shows
unknown, and in --json output databases_limited means nothing when role is
empty. ACCESS shows what a custom user was given with fly mpg users grant.
What it gets from its group roles is under fly mpg roles list. Grants made
with SQL on single tables aren't shown.

With no cluster ID, you pick an organization (unless FLY_ORG is set) and a
cluster from lists in a terminal; without a terminal, or with --json, the
cluster ID is required.`
		short = "List users in a Managed Postgres cluster"
		usage = "list <CLUSTER_ID>"
	)

	cmd := command.New(usage, short, long, runUsersList,
		command.RequireSession,
		requireMacaroonToken,
	)
	cmd.Example = `  fly mpg users list <CLUSTER_ID>
  fly mpg users list <CLUSTER_ID> --json`

	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Aliases = []string{"ls"}

	flag.Add(cmd, flag.JSONOutput())

	return cmd
}

func runUsersList(ctx context.Context) error {
	clusterID := flag.FirstArg(ctx)
	if config.FromContext(ctx).JSONOutput && clusterID == "" {
		return prompt.NonInteractiveError("CLUSTER_ID must be specified when using --json")
	}
	cluster, _, err := ClusterFromArgOrSelect(ctx, clusterID, "")
	if err != nil {
		return err
	}

	if cluster.Version == mpg.VersionV1 {
		return cmdv1.RunUsersList(ctx, cluster.Id)
	}

	return cmdv2.RunUsersList(ctx, cluster.Id)
}

func newUsersCreate() *cobra.Command {
	const (
		long = `Create a database user in a Managed Postgres cluster with a role of
schema_admin, writer, reader or custom. Pass --username and --role, or enter
them when asked in a terminal; without a terminal, --username is required,
and so is --role unless you pass --database.

schema_admin, writer and reader reach every database. custom users get no
access until you give it with fly mpg users grant, or add them to a group
role with fly mpg roles add-member. Only they can be limited to some
databases with --database, so --database without --role means --role custom.
--all-databases gives them every database, including ones created later.
Without either flag, you're asked in a terminal; without a terminal, they get
every database. custom users need a v2 cluster.

With no cluster ID, you pick an organization (unless FLY_ORG is set) and a
cluster from lists in a terminal; without a terminal, the cluster ID is
required.

To give an app a connection string for the new user, use
` + "`fly mpg attach --username`" + `.`
		short = "Create a user in a Managed Postgres cluster"
		usage = "create <CLUSTER_ID>"
	)

	cmd := command.New(usage, short, long, runUsersCreate,
		command.RequireSession,
		requireMacaroonToken,
	)
	cmd.Example = `  fly mpg users create <CLUSTER_ID> --username reporting --role reader
  fly mpg users create <CLUSTER_ID> --username analyst --role custom --all-databases
  fly mpg users create <CLUSTER_ID> --username analyst --role custom --database app1 --database app2`

	cmd.Args = cobra.MaximumNArgs(1)

	flag.Add(cmd,
		flag.String{
			Name:        "username",
			Shorthand:   "u",
			Description: "The username of the user",
		},
		flag.String{
			Name:        "role",
			Shorthand:   "r",
			Description: "The role of the user (schema_admin, writer, reader, or custom)",
		},
		flag.StringArray{
			Name:        "database",
			Shorthand:   "d",
			Description: "Limit a custom user to this database; repeat for more (default: every database, including new ones)",
		},
		flag.Bool{
			Name:        "all-databases",
			Description: "Let the user connect to every database, including ones created later",
		},
	)

	return cmd
}

func runUsersCreate(ctx context.Context) error {
	// Refused before any lookup or prompt: no answer can make them valid.
	if err := cmdv2.CheckDatabasesFlag(ctx); err != nil {
		return err
	}
	if flag.IsSpecified(ctx, "database") && flag.GetBool(ctx, "all-databases") {
		return errors.New("use either --database or --all-databases")
	}
	role := flag.GetString(ctx, "role")
	if flag.IsSpecified(ctx, "database") && role != "" && role != string(flaps.ManagedPostgresUserRoleCustom) {
		return errors.New("--database needs --role custom: only custom users can be limited to databases")
	}

	clusterID := flag.FirstArg(ctx)
	cluster, _, err := ClusterFromArgOrSelect(ctx, clusterID, "")
	if err != nil {
		return err
	}

	if cluster.Version == mpg.VersionV1 {
		if flag.IsSpecified(ctx, "database") {
			return fmt.Errorf("--database is not supported for v1 clusters; migrate the cluster to v2 first")
		}
		if flag.GetString(ctx, "role") == string(flaps.ManagedPostgresUserRoleCustom) {
			return fmt.Errorf("--role custom is not supported for v1 clusters; migrate the cluster to v2 first")
		}

		return cmdv1.RunUsersCreate(ctx, cluster.Id)
	}

	return cmdv2.RunUsersCreate(ctx, cluster.Id)
}

func newUsersSetRole() *cobra.Command {
	const (
		long = `Change a database user's role in a Managed Postgres cluster to
schema_admin, writer, reader or custom. Pass --username and --role, or pick them
from lists in a terminal; without a terminal, both are required.

On a v2 cluster, a schema_admin user that gets another role loses its open
connections. So does a user that is given the role it already has, unless that
role is schema_admin.

A user with a built-in role that becomes custom loses all access until you
give it some with fly mpg users grant. A user without one may lose access it
has through schema public. You're asked to confirm unless the user is
already custom or you pass --yes; without a terminal, --yes is then
required. custom needs a v2 cluster.

A custom user that is limited to some databases, or that was given access,
can't change role. First give it every database with fly mpg users
set-databases --all-databases, and remove its access with fly mpg users
revoke.

With no cluster ID, you pick an organization (unless FLY_ORG is set) and a
cluster from lists in a terminal; without a terminal, the cluster ID is
required.`
		short = "Change a user's role in a Managed Postgres cluster"
		usage = "set-role <CLUSTER_ID>"
	)

	cmd := command.New(usage, short, long, runUsersSetRole,
		command.RequireSession,
		requireMacaroonToken,
	)
	cmd.Example = `  fly mpg users set-role <CLUSTER_ID> --username reporting --role writer
  fly mpg users set-role <CLUSTER_ID> --username reporting --role custom --yes`

	cmd.Aliases = []string{"update-role"}
	cmd.Args = cobra.MaximumNArgs(1)

	flag.Add(cmd,
		flag.String{
			Name:        "username",
			Shorthand:   "u",
			Description: "The username to update",
		},
		flag.String{
			Name:        "role",
			Shorthand:   "r",
			Description: "The new role for the user (schema_admin, writer, reader, or custom)",
		},
		flag.Yes(),
	)

	return cmd
}

func runUsersSetRole(ctx context.Context) error {
	clusterID := flag.FirstArg(ctx)
	cluster, _, err := ClusterFromArgOrSelect(ctx, clusterID, "")
	if err != nil {
		return err
	}

	if cluster.Version == mpg.VersionV1 {
		if flag.GetString(ctx, "role") == string(flaps.ManagedPostgresUserRoleCustom) {
			return fmt.Errorf("--role custom is not supported for v1 clusters; migrate the cluster to v2 first")
		}

		return cmdv1.RunUsersSetRole(ctx, cluster.Id)
	}

	return cmdv2.RunUsersSetRole(ctx, cluster.Id)
}

func newUsersSetDatabases() *cobra.Command {
	const (
		short = "Choose which databases a custom user can connect to"
		long  = `Choose which databases a custom user in a Managed Postgres cluster can
connect to. --database limits the user to the databases named; repeat it
for more. --all-databases gives it every database, including ones created
later. Limiting a user ends its sessions in the databases it loses, so
you're asked to confirm unless you pass --yes.

Pass --username, or pick the user from a list in a terminal. Without
--database or --all-databases, you pick the databases in a terminal.
Without a terminal, or with --json, the cluster ID, --username, one of
--database or --all-databases, and --yes when limiting are all required.

With no cluster ID, you pick an organization (unless FLY_ORG is set) and a
cluster from lists in a terminal. Not available for v1 clusters.`
		usage   = "set-databases <CLUSTER_ID>"
		example = `  fly mpg users set-databases <CLUSTER_ID> --username analyst --database app1 --database app2 --yes
  fly mpg users set-databases <CLUSTER_ID> --username analyst --all-databases
  fly mpg users set-databases <CLUSTER_ID> --username analyst --all-databases --json`
	)

	cmd := command.New(usage, short, long, runUsersSetDatabases,
		command.RequireSession,
		requireMacaroonToken,
	)

	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = example

	flag.Add(cmd,
		flag.String{
			Name:        "username",
			Shorthand:   "u",
			Description: "The custom user to update",
		},
		flag.StringArray{
			Name:        "database",
			Shorthand:   "d",
			Description: "A database the user can connect to; repeat for more",
		},
		flag.Bool{
			Name:        "all-databases",
			Description: "Let the user connect to every database, including ones created later",
		},
		flag.Yes(),
		flag.JSONOutput(),
	)

	return cmd
}

func runUsersSetDatabases(ctx context.Context) error {
	// Refused before any lookup or prompt: no answer can make them valid.
	if err := cmdv2.CheckDatabasesFlag(ctx); err != nil {
		return err
	}
	if flag.IsSpecified(ctx, "database") && flag.GetBool(ctx, "all-databases") {
		return errors.New("use either --database or --all-databases")
	}

	clusterID := flag.FirstArg(ctx)
	if config.FromContext(ctx).JSONOutput {
		// Prompts write to stdout, so with --json nothing may be asked.
		if err := setDatabasesJSONArgsError(ctx, clusterID); err != nil {
			return err
		}
	}
	cluster, _, err := ClusterFromArgOrSelect(ctx, clusterID, "")
	if err != nil {
		return err
	}

	if cluster.Version == mpg.VersionV1 {
		return fmt.Errorf("'fly mpg users set-databases' is not supported for v1 clusters; migrate the cluster to v2 first")
	}

	return cmdv2.RunUsersSetDatabases(ctx, cluster.Id)
}

// setDatabasesJSONArgsError refuses a --json run that would have to ask for
// anything: the cluster, the user, the databases or the confirmation.
func setDatabasesJSONArgsError(ctx context.Context, clusterID string) error {
	switch {
	case clusterID == "":
		return prompt.NonInteractiveError("CLUSTER_ID must be specified when using --json")
	case flag.GetString(ctx, "username") == "":
		return prompt.NonInteractiveError("username must be specified with --username flag when using --json")
	case len(flag.GetStringArray(ctx, "database")) == 0 && !flag.GetBool(ctx, "all-databases"):
		return prompt.NonInteractiveError("--database or --all-databases must be specified when using --json")
	case len(flag.GetStringArray(ctx, "database")) > 0 && !flag.GetYes(ctx):
		return prompt.NonInteractiveError("--yes flag must be specified with --database when using --json")
	}

	return nil
}

func newUsersDelete() *cobra.Command {
	const (
		long = `Delete a database user from a Managed Postgres cluster. This can't be
undone. Pass --username, or pick the user from a list in a terminal.
You're asked to confirm unless you pass --yes; without a terminal,
--username and --yes are required.

With no cluster ID, you pick an organization (unless FLY_ORG is set) and a
cluster from lists in a terminal; without a terminal, the cluster ID is
required.`
		short = "Delete a user from a Managed Postgres cluster"
		usage = "delete <CLUSTER_ID>"
	)

	cmd := command.New(usage, short, long, runUsersDelete,
		command.RequireSession,
		requireMacaroonToken,
	)
	cmd.Example = `  fly mpg users delete <CLUSTER_ID> --username reporting --yes`

	cmd.Aliases = []string{"remove", "rm", "del"}
	cmd.Args = cobra.MaximumNArgs(1)

	flag.Add(cmd,
		flag.String{
			Name:        "username",
			Shorthand:   "u",
			Description: "The username to delete",
		},
		flag.Yes(),
	)

	return cmd
}

func runUsersDelete(ctx context.Context) error {
	clusterID := flag.FirstArg(ctx)
	cluster, _, err := ClusterFromArgOrSelect(ctx, clusterID, "")
	if err != nil {
		return err
	}

	if cluster.Version == mpg.VersionV1 {
		return cmdv1.RunUsersDelete(ctx, cluster.Id)
	}

	return cmdv2.RunUsersDelete(ctx, cluster.Id)
}

func newUsersRotatePassword() *cobra.Command {
	const (
		long = `Give a Managed Postgres user a new password and print it. This can't be
undone: apps using the old password can't open new connections, so update
their DATABASE_URL secrets afterwards. Existing sessions stay open unless
you pass --kill-sessions.

Pass --username, or pick the user from a list in a terminal. You're asked
to confirm unless you pass --yes. Without a terminal, or with --json, the
cluster ID, --username and --yes are all required.

With no cluster ID, you pick an organization (unless FLY_ORG is set) and a
cluster from lists in a terminal. Not available for v1 clusters.`
		short = "Rotate a user's password in a Managed Postgres cluster"
		usage = "rotate-password <CLUSTER_ID>"
	)

	cmd := command.New(usage, short, long, runUsersRotatePassword,
		command.RequireSession,
		requireMacaroonToken,
	)
	cmd.Example = `  fly mpg users rotate-password <CLUSTER_ID> --username reporting
  fly mpg users rotate-password <CLUSTER_ID> --username reporting --kill-sessions --yes --json`

	cmd.Args = cobra.MaximumNArgs(1)

	flag.Add(cmd,
		flag.String{
			Name:        "username",
			Shorthand:   "u",
			Description: "The username whose password to rotate",
		},
		flag.Bool{
			Name:        "kill-sessions",
			Description: "Terminate the user's existing database sessions after rotating the password",
		},
		flag.Yes(),
		flag.JSONOutput(),
	)

	return cmd
}

func runUsersRotatePassword(ctx context.Context) error {
	clusterID := flag.FirstArg(ctx)
	if config.FromContext(ctx).JSONOutput && clusterID == "" {
		return prompt.NonInteractiveError("CLUSTER_ID must be specified when using --json")
	}
	cluster, _, err := ClusterFromArgOrSelect(ctx, clusterID, "")
	if err != nil {
		return err
	}

	// Unlike the sibling commands there is no v1 implementation to route to:
	// the legacy API has no password rotation endpoint.
	if cluster.Version == mpg.VersionV1 {
		return fmt.Errorf("'fly mpg users rotate-password' is not supported for v1 clusters; migrate the cluster to v2 first")
	}

	return cmdv2.RunUsersRotatePassword(ctx, cluster.Id)
}
