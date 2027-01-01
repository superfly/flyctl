package mpg

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/command"
	cmdv1 "github.com/superfly/flyctl/internal/command/mpg/v1"
	cmdv2 "github.com/superfly/flyctl/internal/command/mpg/v2"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagnames"
	"github.com/superfly/flyctl/internal/mpgutil"
	"github.com/superfly/flyctl/internal/uiex/mpg"
	"github.com/superfly/flyctl/proxy"
)

func newProxy() (cmd *cobra.Command) {
	const (
		long = `Forward a local port to a Managed Postgres cluster over your
organization's WireGuard network, so any Postgres client on your machine
can connect to it. By default it listens on 127.0.0.1:16380; change this
with --bind-addr and --local-port. The proxy runs until you stop it.

With no cluster ID, you pick an organization (unless FLY_ORG is set) and a
cluster from lists in a terminal; without a terminal, the cluster ID is
required. To open psql directly, use ` + "`fly mpg connect`" + `.

The proxy doesn't choose a user or a database. A user limited to some
databases can connect only to those.`

		short = "Proxy a local port to a Managed Postgres cluster"
		usage = "proxy <CLUSTER ID>"
	)

	cmd = command.New(usage, short, long, runProxy, command.RequireSession, requireMacaroonToken)
	cmd.Example = `  fly mpg proxy <CLUSTER_ID>
  fly mpg proxy <CLUSTER_ID> --local-port 15432`

	flag.Add(cmd,
		flag.String{
			Name:        flagnames.BindAddr,
			Shorthand:   "b",
			Default:     "127.0.0.1",
			Description: "Local address to bind to",
		},
		flag.String{
			Name:        flagnames.LocalPort,
			Shorthand:   "p",
			Default:     mpgutil.DefaultLocalProxyPort,
			Description: "Local port to proxy on",
		},
	)

	cmd.Args = cobra.MaximumNArgs(1)

	return cmd
}

func runProxy(ctx context.Context) (err error) {
	localProxyPort := flag.GetString(ctx, flagnames.LocalPort)

	// Fail before the cluster lookup and tunnel setup, which take several
	// seconds, so a caller that restarts the proxy learns the port is taken.
	if err := proxy.CheckLocalPort(flag.GetBindAddr(ctx), localProxyPort); err != nil {
		return err
	}

	clusterID := flag.FirstArg(ctx)
	cluster, orgSlug, err := ClusterFromArgOrSelect(ctx, clusterID, "")
	if err != nil {
		return err
	}

	// Resolve org slug alias for wireguard tunnel
	resolvedOrgSlug, err := AliasedOrganizationSlug(ctx, orgSlug)
	if err != nil {
		return fmt.Errorf("failed to resolve organization slug: %w", err)
	}

	if cluster.Version == mpg.VersionV1 {
		return cmdv1.RunProxy(ctx, cluster.Id, resolvedOrgSlug, localProxyPort)
	}

	return cmdv2.RunProxy(ctx, cluster.Id, resolvedOrgSlug, localProxyPort)
}
