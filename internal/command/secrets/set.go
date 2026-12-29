package secrets

import (
	"context"
	"errors"
	"fmt"
	"github.com/superfly/flyctl/internal/tracing"

	"github.com/spf13/cobra"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/helpers"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/appsecrets"
	"github.com/superfly/flyctl/internal/cmdutil"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/requestauth"
)

func newSet() (cmd *cobra.Command) {
	const (
		long = `Set one or more encrypted secrets for an app, passed as NAME=VALUE
arguments. Use NAME=- to read that secret's value from standard input
(piped input only, up to 64 KiB).

After saving the secrets, the command updates the app's Machines that Fly
Launch manages (not ones made with ` + "`fly machine run`" + `), each with its current
configuration and image rather than your local fly.toml, so they pick up the
new values. Running Machines are restarted and stopped ones stay stopped,
unless the app's deployed configuration uses the bluegreen strategy, which
replaces the Machines. With ` + "`--detach`" + `, it doesn't wait for health checks.
If the app has never been deployed and has no Machines, the secrets are
saved for the first deploy.

With ` + "`--stage`" + `, the secrets are saved but no Machines are updated; run
` + "`fly secrets deploy`" + ` or ` + "`fly deploy`" + ` to apply them.`
		short = "Set one or more encrypted secrets for an app"
		usage = "set [flags] NAME=VALUE NAME=VALUE ..."
	)

	cmd = command.New(usage, short, long, runSet, command.RequireSession, command.RequireAppName)

	flag.Add(cmd,
		sharedFlags,
	)

	cmd.Args = cobra.MinimumNArgs(1)

	return cmd
}

func runSet(ctx context.Context) (err error) {
	appName := appconfig.NameFromContext(ctx)

	flapsClient := flapsutil.ClientFromContext(ctx)

	app, err := tracing.WorkflowStepWithCode(ctx, "lookup_app", tracing.WorkflowErrorAppLookup, func(ctx context.Context) (*flaps.App, error) { return flapsClient.GetApp(ctx, appName) })
	if err != nil {
		return command.AppLookupError(ctx, appName, err)
	}

	secrets, err := cmdutil.ParseKVStringsToMap(flag.Args(ctx))
	if err != nil {
		return tracing.WithWorkflowErrorCode(fmt.Errorf("could not parse secrets: %w", err), tracing.WorkflowErrorSecretsInput)
	}

	for k, v := range secrets {
		if v == "-" {
			if !helpers.HasPipedStdin() {
				return tracing.WithWorkflowErrorCode(fmt.Errorf("secret `%s` expects standard input but none provided", k), tracing.WorkflowErrorSecretsInput)
			}
			inval, err := helpers.ReadStdin(64 * 1024)
			if err != nil {
				return tracing.WithWorkflowErrorCode(fmt.Errorf("error reading stdin for '%s': %w", k, err), tracing.WorkflowErrorSecretsInput)
			}
			secrets[k] = inval
		}
	}

	if len(secrets) < 1 {
		return tracing.WithWorkflowErrorCode(errors.New("requires at least one SECRET=VALUE pair"), tracing.WorkflowErrorSecretsInput)
	}

	return SetSecretsAndDeploy(ctx, flapsClient, app, secrets, DeploymentArgs{
		Stage:    flag.GetBool(ctx, "stage"),
		Detach:   flag.GetBool(ctx, "detach"),
		CheckDNS: flag.GetBool(ctx, "dns-checks"),
	})
}

func SetSecretsAndDeploy(ctx context.Context, flapsClient flapsutil.FlapsClient, app *flaps.App, secrets map[string]string, args DeploymentArgs) error {
	ctx = requestauth.WithOrganizations(ctx, uint64(app.Organization.InternalNumericID))
	if err := tracing.WorkflowPhase(ctx, "update_secrets", func(ctx context.Context) error { return appsecrets.Update(ctx, flapsClient, app.Name, secrets, nil) }); err != nil {
		return updateError(err)
	}

	if err := DeploySecrets(ctx, app.Name, args); err != nil {
		return fmt.Errorf("secrets were updated, but deployment failed: %w", err)
	}

	return nil
}
