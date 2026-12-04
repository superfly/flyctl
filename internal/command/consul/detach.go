package consul

import (
	"context"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/secrets"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
)

func newDetach() *cobra.Command {
	const (
		short = "Detach Consul cluster from an app"
		long  = `Remove the ` + consulUrlDefaultVariableName + ` secret (or the one named by
` + "`--variable-name`" + `) from the app, then update the Machines that Fly Launch
manages, restarting the running ones, so they drop it. Only the secret is
removed; this command does not delete the Consul cluster. If the app has
never been deployed and has no Machines, the change is staged for the first
deploy instead.`
		usage = "detach"
	)
	cmd := command.New(usage, short, long, runDetach,
		command.RequireSession,
		command.RequireAppName,
	)
	cmd.Args = cobra.NoArgs
	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.YesNoop(),
		flag.String{
			Name:        "variable-name",
			Default:     consulUrlDefaultVariableName,
			Description: "The secret name that will be removed from the app.",
		},
	)

	return cmd
}

// unsetSecretsAndDeploy is secrets.UnsetSecretsAndDeploy, swapped in tests
// to see the arguments runDetach passes.
var unsetSecretsAndDeploy = secrets.UnsetSecretsAndDeploy

func runDetach(ctx context.Context) error {
	var (
		appName    = appconfig.NameFromContext(ctx)
		secretName = flag.GetString(ctx, "variable-name")
	)

	flapsClient := flapsutil.ClientFromContext(ctx)

	app, err := flapsClient.GetApp(ctx, appName)
	if err != nil {
		return err
	}

	secretsToUnset := []string{secretName}
	err = unsetSecretsAndDeploy(ctx, flapsClient, app, secretsToUnset, secrets.DeploymentArgs{
		Stage:    false,
		Detach:   false,
		CheckDNS: true,
		// --yes is there so scripts can pass it to every destructive
		// command; it mustn't confirm detaching a volume here.
		IgnoreYes: true,
	})

	return err
}
