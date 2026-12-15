// Package apps implements the apps command chain.
package apps

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
)

// New initializes and returns a new apps Command.
func New() *cobra.Command {
	const (
		long = `Create, list, restart, move and destroy Fly apps. Run ` + "`fly apps list`" + ` to see
the apps you can access, or ` + "`fly launch`" + ` to create and deploy a new app from
source code.`
		short = "Manage Fly apps"
	)

	// TODO: list should also accept the --org param
	// TODO: list should also accept the --platform param

	apps := command.New("apps", short, long, nil)
	apps.Aliases = []string{"app"}

	apps.AddCommand(
		newList(),
		newCreate(),
		newDestroy(),
		newRestart(),
		newMove(),
		newResume(),
		newSuspend(),
		NewOpen(),
		NewReleases(),
		newErrors(),
		newMetrics(),
	)

	return apps
}

// BuildContextForApp is BuildContext for an app fetched through Flaps.
func BuildContextForApp(ctx context.Context, app *flaps.App) (context.Context, error) {
	return BuildContextForNetwork(ctx, app.Organization.Slug, flapsutil.NetworkName(app))
}

// BuildContextForNetwork establishes an agent tunnel into the given org network
// and stores the resulting dialer in the context. network is the name the web
// API uses for the network, which is empty for the org's default network.
func BuildContextForNetwork(ctx context.Context, orgSlug, network string) (context.Context, error) {
	client := flyutil.ClientFromContext(ctx)

	agentclient, err := agent.Establish(ctx, client)
	if err != nil {
		return nil, fmt.Errorf("can't establish agent %w", err)
	}

	dialer, err := agentclient.Dialer(ctx, orgSlug, network)
	if err != nil {
		return nil, fmt.Errorf("can't build tunnel for %s: %s", orgSlug, err)
	}
	ctx = agent.DialerWithContext(ctx, dialer)

	return ctx, nil
}
