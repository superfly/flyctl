package destroy

import (
	"context"
	"errors"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/apps"
	"github.com/superfly/flyctl/internal/command/launch/apptemplate"
	"github.com/superfly/flyctl/internal/flag"
)

// TODO: deprecate & remove
func New() *cobra.Command {
	const (
		long = `The DESTROY command will remove an application
from the Fly platform.
`
		short = "Permanently destroys an app"
		usage = "destroy <APPNAME>"
	)

	destroy := command.New(usage, short, long, runDestroy,
		command.RequireSession)
	destroy.Hidden = true
	destroy.Deprecated = "use `fly apps destroy` instead"

	destroy.Args = cobra.MaximumNArgs(1)

	flag.Add(destroy,
		flag.Yes(),
		flag.String{
			Name:        "template-app",
			Description: "Destroy an app that fly launch --template made on this computer, and every service it made",
		},
	)

	return destroy
}

func runDestroy(ctx context.Context) error {
	if app := flag.GetString(ctx, "template-app"); app != "" {
		if flag.FirstArg(ctx) != "" {
			return errors.New("give the app with --template-app or as an argument, not both")
		}
		return apptemplate.Destroy(ctx, app)
	}
	if flag.FirstArg(ctx) == "" {
		return errors.New("name the app to destroy")
	}
	return apps.RunDestroy(ctx)
}
