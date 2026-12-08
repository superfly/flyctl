package sentry_ext

import (
	"context"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	extensions_core "github.com/superfly/flyctl/internal/command/extensions/core"
	"github.com/superfly/flyctl/internal/command/secrets"
	"github.com/superfly/flyctl/internal/flag"
)

func create() (cmd *cobra.Command) {

	const (
		short = "Provision a Sentry project for a Fly.io app"
		long  = `Provision a Sentry project for an app. Run the command in an app
directory or pass ` + "`--app`" + `; it fails if the app already has a Sentry
project.

The first time you use Sentry you must accept its terms of service;
` + "`--yes`" + ` accepts them, and is required to do so without a terminal.

The values Sentry provides are set as secrets on the app and its
machines restart to pick them up; if the app hasn't been deployed yet,
they take effect on its first deploy. If any of those secrets already
exist, none are set, and the values are printed for you to set yourself.`
	)

	cmd = command.New("create", short, long, runSentryCreate, command.RequireSession, command.RequireAppName)
	cmd.Deprecated = "Sentry is no longer accepting new Fly.io extension integrations; sign up at https://sentry.io/signup/ instead."
	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		extensions_core.SharedFlags,
	)

	return cmd
}

func runSentryCreate(ctx context.Context) (err error) {
	appName := appconfig.NameFromContext(ctx)

	extension, err := extensions_core.ProvisionExtension(ctx, extensions_core.ExtensionParams{
		AppName:  appName,
		Provider: "sentry",
	})
	if extension.SetsSecrets {
		err = secrets.DeploySecrets(ctx, extension.App.Name, secrets.DeploymentArgs{
			Stage:    false,
			Detach:   false,
			CheckDNS: true,
		})
	}

	return
}
