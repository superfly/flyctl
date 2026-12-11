package mpg

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/command"
	cmdv1 "github.com/superfly/flyctl/internal/command/mpg/v1"
	cmdv2 "github.com/superfly/flyctl/internal/command/mpg/v2"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagnames"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/mpgutil"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/uiex/mpg"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/proxy"
)

func newConnect() (cmd *cobra.Command) {
	const (
		long = `Open a psql session to a Managed Postgres database. This starts a proxy
to the cluster over your organization's WireGuard network on local port
16380, or on a free port if 16380 is in use, and runs psql against it, so
several connects can run at once.

With no cluster ID, you pick an organization (unless FLY_ORG is set) and a
cluster from lists in a terminal; without a terminal, the cluster ID is
required. In a terminal, you also pick the user and database unless you pass
--username and --database; otherwise the cluster's default credentials and
database are used.

Press Ctrl+C to cancel a running query, and Ctrl+C twice within two
seconds to end the session. To connect with another client, use
` + "`fly mpg proxy`" + `.

With --command or --file, psql stops at the first SQL error and skips its
startup file. The cluster ID is then required, and you're not asked for a
user or database: the cluster's defaults are used unless you pass
--username and --database. See the examples for scripted usage.

An interactive session needs psql installed and on your PATH. --command and
--file don't: without psql, flyctl runs the SQL with its own Postgres client,
which takes SQL only (no psql meta-commands such as \copy, and no COPY to
STDOUT) and sends each command or file as one query, so a file's statements
succeed or fail together. It also loads pg_dump output: a file with rows
after COPY ... FROM STDIN, up to a line holding only \., is sent as several
queries in one transaction, so it still succeeds or fails as a whole, unless
the file runs its own COMMIT.
--file - reads the SQL from stdin. --json always uses that client and
prints one JSON object per statement, with its command tag, rows affected,
columns and rows; numbers stay numbers and NULL is null.`

		example = `  fly mpg connect <CLUSTER_ID> -c 'select count(*) from orders'
  fly mpg connect <CLUSTER_ID> -f migrations.sql
  # Load pg_dump output, with or without psql installed:
  fly mpg connect <CLUSTER_ID> -f dump.sql
  fly mpg connect <CLUSTER_ID> -c 'select * from orders' -- --csv -t
  # Piped SQL keeps psql defaults; enable ON_ERROR_STOP explicitly:
  cat queries.sql | fly mpg connect <CLUSTER_ID> -- -v ON_ERROR_STOP=1
  fly mpg connect <CLUSTER_ID> --database app --username reader -c 'select current_user'
  fly mpg connect <CLUSTER_ID> -c 'select id, email from users limit 5' --json`

		short = "Connect to a Managed Postgres database with psql"
		usage = "connect <CLUSTER ID>"
	)

	cmd = command.New(usage, short, long, runConnect, command.RequireSession, requireMacaroonToken)

	cmd.Example = example
	cmd.SilenceUsage = true

	flag.Add(cmd,
		flag.StringArray{
			Name:        "command",
			Shorthand:   "c",
			Description: "The SQL command to run and exit (repeatable; mutually exclusive with --file)",
		},
		flag.StringArray{
			Name:        "file",
			Shorthand:   "f",
			Description: "The SQL file to run and exit (repeatable, - for stdin; mutually exclusive with --command)",
		},
		flag.String{
			Name:        "database",
			Shorthand:   "d",
			Description: "The database to connect to",
		},
		flag.String{
			Name:        "username",
			Shorthand:   "u",
			Description: "The username to connect as",
		},
		flag.Bool{
			Name:        flagnames.JSONOutput,
			Shorthand:   "j",
			Description: "Run --command or --file without psql and print the results as JSON",
		},
	)
	cmd.Args = func(cmd *cobra.Command, args []string) error {
		if n := cmd.ArgsLenAtDash(); n >= 0 {
			args = args[:n]
		}

		return cobra.MaximumNArgs(1)(cmd, args)
	}

	return cmd
}

func runConnect(ctx context.Context) (err error) {
	clusterID := clusterIDFromArgs(ctx)
	if flag.IsSpecified(ctx, "command") && flag.IsSpecified(ctx, "file") {
		return tracing.WithWorkflowErrorCode(fmt.Errorf("--command and --file are mutually exclusive; use psql arguments after -- when both are needed in a specific order"), tracing.WorkflowErrorMPGSQLInput)
	}
	if (flag.IsSpecified(ctx, "command") || flag.IsSpecified(ctx, "file")) && clusterID == "" {
		return tracing.WithWorkflowErrorCode(errors.New("cluster ID must be specified when using --command or --file"), tracing.WorkflowErrorMPGSQLInput)
	}

	psqlPath, err := tracing.WorkflowStepWithCode(ctx, "locate_psql", tracing.WorkflowErrorMPGPsqlUnavailable, func(ctx context.Context) (string, error) {
		return psqlPathFor(ctx, mpgutil.PsqlOptionsFromContext(ctx), exec.LookPath)
	})
	if err != nil {
		return err
	}

	var orgSlug string

	var cluster *mpg.Cluster
	err = tracing.WorkflowPhaseWithCode(ctx, "lookup_cluster", tracing.WorkflowErrorMPGClusterLookup, func(ctx context.Context) error {
		var err error
		cluster, orgSlug, err = ClusterFromArgOrSelect(ctx, clusterID, "")
		return err
	})
	if err != nil {
		return err
	}

	// Resolve org slug alias for wireguard tunnel
	resolvedOrgSlug, err := tracing.WorkflowStepWithCode(ctx, "lookup_organization", tracing.WorkflowErrorOrganizationLookup, func(ctx context.Context) (string, error) { return AliasedOrganizationSlug(ctx, orgSlug) })
	if err != nil {
		return fmt.Errorf("failed to resolve organization slug: %w", err)
	}

	// 16380 as before when nothing listens on it. Otherwise a free port, so
	// connects can run in parallel and next to fly mpg proxy instead of
	// failing with "16380 is already in use".
	localProxyPort := proxy.PortOrFree(mpgutil.DefaultLocalProxyPort)

	if cluster.Version == mpg.VersionV1 {
		return cmdv1.RunConnect(ctx, cluster.Id, resolvedOrgSlug, localProxyPort, psqlPath)
	}

	return cmdv2.RunConnect(ctx, cluster.Id, resolvedOrgSlug, localProxyPort, psqlPath)
}

// clusterIDFromArgs returns the cluster ID given before "--", if any.
// Everything after "--" belongs to psql.
func clusterIDFromArgs(ctx context.Context) string {
	if flag.FromContext(ctx).ArgsLenAtDash() == 0 {
		return ""
	}

	return flag.FirstArg(ctx)
}

// psqlPathFor returns the psql to run, or "" when the SQL should run with
// flyctl's built-in client: always for --json, and for --command or --file
// when psql isn't installed. An interactive session, or psql arguments after
// "--", still need psql.
func psqlPathFor(ctx context.Context, options mpgutil.PsqlOptions, lookPath func(string) (string, error)) (string, error) {
	if options.JSON {
		if !options.Scripted() {
			return "", errors.New("--json needs SQL to run: pass it with --command or --file")
		}
		if len(options.ExtraArgs) > 0 {
			return "", fmt.Errorf("psql arguments after -- can't be used with --json, which doesn't run psql: %s", strings.Join(options.ExtraArgs, " "))
		}

		return "", nil
	}

	psqlPath, err := lookPath("psql")
	if err == nil {
		return psqlPath, nil
	}

	const install = "Install the PostgreSQL client tools and add their bin directory to PATH: https://www.postgresql.org/download/"
	switch {
	case !options.Scripted():
		return "", flyerr.WithSuggestion(
			fmt.Errorf("an interactive session needs psql, which isn't installed: %w", err),
			install+"\nTo run SQL without psql, pass it with --command or --file (--file - reads it from stdin), e.g. fly mpg connect <CLUSTER_ID> -c 'select 1' or fly mpg connect <CLUSTER_ID> -f dump.sql",
		)
	case len(options.ExtraArgs) > 0:
		return "", flyerr.WithSuggestion(
			fmt.Errorf("psql arguments after -- need psql, which isn't installed: %w", err),
			install+"\nOr drop the arguments after -- to run the SQL with flyctl's built-in client.",
		)
	}

	fmt.Fprintln(iostreams.FromContext(ctx).ErrOut, "psql isn't installed, so flyctl is running the SQL with its built-in Postgres client.")

	return "", nil
}
