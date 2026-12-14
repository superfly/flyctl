package mpg

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/command"
	cmdv2 "github.com/superfly/flyctl/internal/command/mpg/v2"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/uiex/mpg"
)

// maxSlowQueryRange is the longest range the API accepts.
const maxSlowQueryRange = 7 * 24 * time.Hour

func newQueries() *cobra.Command {
	const (
		short = "Show active and slow queries in a Managed Postgres cluster"
		long  = `Show what a Managed Postgres cluster is running now, with
` + "`fly mpg queries active`" + `, and which queries have taken the most time, with
` + "`fly mpg queries slow`" + `. Not available for v1 clusters.`
	)

	cmd := command.New("queries", short, long, nil)

	cmd.AddCommand(
		newQueriesActive(),
		newQueriesSlow(),
	)

	return cmd
}

func newQueriesActive() *cobra.Command {
	const (
		long = `List the sessions in a database of a Managed Postgres cluster, with the
query, state, wait event and duration of each. The table shortens long
queries; --json has the full text, the client address and the time spent
in the current state.

With no --database, the cluster's only database is used; if there are
several, you pick one in a terminal, and without a terminal --database is
required.

With no cluster ID, you pick an organization (unless FLY_ORG is set) and a
cluster from lists in a terminal; without a terminal, the cluster ID is
required. Not available for v1 clusters.`
		short = "List active queries in a Managed Postgres database"
		usage = "active [CLUSTER_ID]"
	)

	cmd := command.New(usage, short, long, runQueriesActive,
		command.RequireSession,
		requireMacaroonToken,
	)
	cmd.Example = `  fly mpg queries active <CLUSTER_ID> --database app
  fly mpg queries active <CLUSTER_ID> --database app --json`

	cmd.Args = cobra.MaximumNArgs(1)

	flag.Add(cmd,
		flag.String{
			Name:        "database",
			Shorthand:   "d",
			Description: "The database to show active queries for",
		},
		flag.JSONOutput(),
	)

	return cmd
}

func runQueriesActive(ctx context.Context) error {
	cluster, _, err := ClusterFromArgOrSelect(ctx, flag.FirstArg(ctx), "")
	if err != nil {
		return err
	}

	if cluster.Version == mpg.VersionV1 {
		return errors.New("'fly mpg queries active' is not supported for v1 clusters; migrate the cluster to v2 first")
	}

	return cmdv2.RunQueriesActive(ctx, cluster.Id, flag.GetString(ctx, "database"))
}

func newQueriesSlow() *cobra.Command {
	const (
		long = `List the 20 queries with the highest total execution time in a Managed
Postgres cluster, across its databases except postgres. Each has its call
count and its total, mean and maximum execution time. The table shortens
long queries; --json has the full text.

The numbers add up since Postgres last reset its statistics, not only over
--range: the range sets how far back to look for the latest numbers, so a
longer one also finds queries that are no longer reported.

With no cluster ID, you pick an organization (unless FLY_ORG is set) and a
cluster from lists in a terminal; without a terminal, the cluster ID is
required. Not available for v1 clusters.`
		short = "List the slowest queries in a Managed Postgres cluster"
		usage = "slow [CLUSTER_ID]"
	)

	cmd := command.New(usage, short, long, runQueriesSlow,
		command.RequireSession,
		requireMacaroonToken,
	)
	cmd.Example = `  fly mpg queries slow <CLUSTER_ID>
  fly mpg queries slow <CLUSTER_ID> --range 24h --json`

	cmd.Args = cobra.MaximumNArgs(1)

	flag.Add(cmd,
		flag.Duration{
			Name:        "range",
			Description: "How far back to look for query statistics, from 1s to 168h (7 days)",
			Default:     time.Hour,
		},
		flag.JSONOutput(),
	)

	return cmd
}

func runQueriesSlow(ctx context.Context) error {
	lookback := flag.GetDuration(ctx, "range")
	if lookback < time.Second || lookback > maxSlowQueryRange || lookback%time.Second != 0 {
		return fmt.Errorf("--range must be a whole number of seconds from 1s to 168h, got %s", lookback)
	}

	cluster, _, err := ClusterFromArgOrSelect(ctx, flag.FirstArg(ctx), "")
	if err != nil {
		return err
	}

	if cluster.Version == mpg.VersionV1 {
		return errors.New("'fly mpg queries slow' is not supported for v1 clusters; migrate the cluster to v2 first")
	}

	return cmdv2.RunQueriesSlow(ctx, cluster.Id, lookback)
}
