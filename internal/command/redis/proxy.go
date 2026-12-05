package redis

import (
	"context"
	"errors"
	"fmt"
	"io"

	genq "github.com/Khan/genqlient/graphql"
	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/gql"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagnames"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/proxy"
)

func newProxy() (cmd *cobra.Command) {
	const (
		short = "Proxy a local port to an Upstash Redis database"
		long  = `Forward local port 16379 to an Upstash Redis database over your
organization's private network, and print the database password so you can
connect with any Redis client.

Give the database's name as the argument, or leave it out to pick from a
list, which needs a terminal; pass ` + "`--org`" + ` or set ` + "`FLY_ORG`" + ` to list
only one organization's databases.

It listens on every interface, so containers and other hosts can connect
too; pass ` + "`--bind-addr 127.0.0.1`" + ` to accept connections from this machine
only. For a redis-cli session, use ` + "`fly redis connect`" + ` instead.`

		usage = "proxy [name]"
	)

	cmd = command.New(usage, short, long, runProxy, command.RequireSession)
	cmd.Args = cobra.MaximumNArgs(1)

	flag.Add(cmd,
		flag.Org(),
		flag.Region(),
		flag.String{
			Name:        flagnames.BindAddr,
			Shorthand:   "b",
			Description: "Local address to bind to, such as 127.0.0.1 to accept connections from this machine only (default: every interface)",
		},
	)

	return cmd
}

func runProxy(ctx context.Context) (err error) {
	localProxyPort := "16379"
	params, password, err := getRedisProxyParams(ctx, localProxyPort)
	if err != nil {
		return err
	}

	printProxyInfo(iostreams.FromContext(ctx).Out, localProxyPort, password)

	return proxy.Connect(ctx, params)
}

// printProxyInfo tells the user where to connect and with which password. It
// writes to out rather than through the logger, which also writes to
// flyctl's log file and hides Info lines at higher log levels.
func printProxyInfo(out io.Writer, port, password string) {
	fmt.Fprintf(out, "Proxying redis to port \"%s\" with password \"%s\"\n", port, password)
}

func getRedisProxyParams(ctx context.Context, localProxyPort string) (*proxy.ConnectParams, string, error) {
	client := flyutil.ClientFromContext(ctx)
	orgSlug := flag.GetOrg(ctx)

	// A name picks one database, so --org and FLY_ORG only matter for the list.
	name := flag.FirstArg(ctx)
	switch {
	case len(flag.Args(ctx)) > 0 && name == "":
		// Usually an unset variable in a script; listing would hide that.
		return nil, "", errors.New("the database name is empty; pass a name, or leave the argument out to pick from a list")
	case name == "":
		if !iostreams.FromContext(ctx).IsInteractive() {
			return nil, "", errNoName
		}
		if orgSlug != "" {
			if _, err := uiexutil.ClientFromContext(ctx).GetOrganization(ctx, orgSlug); err != nil {
				return nil, "", err
			}
		}

		var err error
		if name, err = selectDatabase(ctx, client.GenqClient(), orgSlug); err != nil {
			return nil, "", err
		}
	}

	database, err := getRedis(ctx, client.GenqClient(), name)
	if err != nil {
		return nil, "", err
	}

	agentclient, err := agent.Establish(ctx, client)
	if err != nil {
		return nil, "", err
	}

	dialer, err := agentclient.ConnectToTunnel(ctx, database.Organization.Slug, "", false)
	if err != nil {
		return nil, "", err
	}

	return &proxy.ConnectParams{
		Ports:            []string{localProxyPort, "6379"},
		BindAddr:         flag.GetBindAddr(ctx),
		OrganizationSlug: database.Organization.Slug,
		Dialer:           dialer,
		RemoteHost:       database.PrivateIp,
	}, database.Password, nil
}

// errNoName is returned when there's no database name and no terminal to
// pick one on.
var errNoName = prompt.NonInteractiveError("can't choose a Redis database when not running interactively; pass its name as an argument (`fly redis list` shows them)")

// selectDatabase asks which Redis database to use, listing only orgSlug's
// databases when it's set, and returns its name.
func selectDatabase(ctx context.Context, client genq.Client, orgSlug string) (string, error) {
	var names, options []string

	if orgSlug != "" {
		result, err := gql.ListOrganizationAddOns(ctx, client, orgSlug, gql.AddOnTypeUpstashRedis)
		if err != nil {
			return "", err
		}

		for _, database := range result.Organization.AddOns.Nodes {
			names = append(names, database.Name)
			options = append(options, fmt.Sprintf("%s (%s) %s", database.Name, database.PrimaryRegion, orgSlug))
		}
	} else {
		result, err := gql.ListAddOns(ctx, client, gql.AddOnTypeUpstashRedis)
		if err != nil {
			return "", err
		}

		for _, database := range result.AddOns.Nodes {
			names = append(names, database.Name)
			options = append(options, fmt.Sprintf("%s (%s) %s", database.Name, database.PrimaryRegion, database.Organization.Slug))
		}
	}

	if len(names) == 0 {
		return "", errors.New("no Upstash Redis databases found; create one with `fly redis create`")
	}

	var index int
	switch err := prompt.Select(ctx, &index, "Select a database to connect to", "", options...); {
	case prompt.IsNonInteractive(err):
		return "", errNoName
	case err != nil:
		return "", err
	}

	return names[index], nil
}
