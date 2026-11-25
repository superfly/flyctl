package consul

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/secrets"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
)

const (
	consulUrlDefaultVariableName = "FLY_CONSUL_URL"
)

func newAttach() *cobra.Command {
	const (
		short = "Attach Consul cluster to an app"
		long  = `Enable a Fly.io-managed Consul cluster for the app and store its URL in
the ` + consulUrlDefaultVariableName + ` secret, or in the secret named by ` + "`--variable-name`" + `.

Setting the secret then updates the Machines that Fly Launch manages,
restarting the running ones, so they pick it up. Other Machines in the app
aren't updated. If the app has never been deployed and has no Machines, the
secret is staged for the first deploy instead.`
		usage = "attach"
	)
	cmd := command.New(usage, short, long, runAttach,
		command.RequireSession,
		command.RequireAppName,
	)
	cmd.Args = cobra.NoArgs
	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.String{
			Name:        "variable-name",
			Default:     consulUrlDefaultVariableName,
			Description: "The environment variable name that will be added to the consuming app.",
		},
	)

	return cmd
}

func runAttach(ctx context.Context) error {
	var (
		apiClient  = flyutil.ClientFromContext(ctx)
		appName    = appconfig.NameFromContext(ctx)
		secretName = flag.GetString(ctx, "variable-name")
	)

	flapsClient := flapsutil.ClientFromContext(ctx)

	app, err := flapsClient.GetApp(ctx, appName)
	if err != nil {
		return err
	}

	consulPayload, err := apiClient.EnablePostgresConsul(ctx, appName)
	if err != nil {
		return fmt.Errorf("failed to enable consul for app %s: %w", appName, err)
	}
	secretsToSet := map[string]string{
		secretName: consulPayload.ConsulURL,
	}
	err = secrets.SetSecretsAndDeploy(ctx, flapsClient, app, secretsToSet, secrets.DeploymentArgs{
		Stage:    false,
		Detach:   false,
		CheckDNS: true,
	})

	return err
}
