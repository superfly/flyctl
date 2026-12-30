package secrets

import (
	"context"
	"errors"
	"fmt"
	"github.com/superfly/flyctl/internal/tracing"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/appsecrets"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/deploy"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/requestauth"
	"github.com/superfly/flyctl/internal/sentry"
	"github.com/superfly/flyctl/iostreams"
)

var sharedFlags = flag.Set{
	flag.App(),
	flag.AppConfig(),
	flag.Detach(),
	flag.Bool{
		Name:        "stage",
		Description: "Stage secret changes without deploying to Machines",
	},
	flag.Bool{
		Name:        "dns-checks",
		Description: "Perform DNS checks during deployment",
		Default:     true,
	},
}

func New() *cobra.Command {
	const (
		long = `Manage an app's secrets. Secrets are encrypted values that your app's
Machines receive as environment variables at runtime. Names are case
sensitive and stored as-is.

Use ` + "`fly secrets set`" + ` and ` + "`fly secrets unset`" + ` to change secrets; by default
each change updates the app's Machines that Fly Launch manages and restarts
the running ones so they pick it up. Add ` + "`--stage`" + ` to change secrets without
restarting, then apply staged changes later with ` + "`fly secrets deploy`" + ` or
your next ` + "`fly deploy`" + `. Use ` + "`fly secrets list`" + ` to see names, digests and
deployment status.`

		short = "Manage app secrets"
	)

	secrets := command.New("secrets", short, long, nil)

	secrets.AddCommand(
		newList(),
		newSet(),
		newSync(),
		newUnset(),
		newImport(),
		newDeploy(),
		newKeys(),
	)

	return secrets
}

type DeploymentArgs struct {
	Stage    bool
	Detach   bool
	CheckDNS bool
	// IgnoreYes keeps the running command's --yes from answering the
	// deployment's prompts, such as detaching a volume.
	IgnoreYes bool
	// fly secrets deploy checks for Launch Machines before calling DeploySecrets.
	sawLaunchMachine bool
}

// newMachineDeployment is deploy.NewMachineDeployment, swapped in tests to
// see the arguments DeploySecrets passes.
var newMachineDeployment = deploy.NewMachineDeployment

// DeploySecrets deploys machines with the new secret if this step is not to be skipped.
func DeploySecrets(ctx context.Context, appName string, args DeploymentArgs) error {
	out := iostreams.FromContext(ctx).Out

	if args.Stage {
		fmt.Fprint(out, "Secrets have been staged, but not set on VMs. Deploy or update machines in this app for the secrets to take effect.\n")

		return nil
	}

	// Due to https://github.com/superfly/web/issues/1397 we have to be extra careful
	flapsClient := flapsutil.ClientFromContext(ctx)
	if flapsClient == nil {
		return fmt.Errorf("flaps client missing from context")
	}
	app, err := flapsClient.GetApp(ctx, appName)
	if err != nil {
		return tracing.MachineFailureSite(ctx, "secrets.app", fmt.Errorf("error getting app: %w", err))
	}

	ctx = requestauth.WithOrganizations(ctx, uint64(app.Organization.InternalNumericID))
	machines, _, err := flapsClient.ListFlyAppsMachines(ctx, app.Name)
	if err != nil {
		return tracing.MachineFailureSite(ctx, "secrets.machines", err)
	}
	if !app.Deployed() && len(machines) == 0 {
		fmt.Fprintln(out, "Secrets are staged for the first deployment")

		return nil
	}

	// It would be confusing for setting secrets to deploy the current fly.toml file.
	// Instead, we always grab the currently deployed app config
	cfg, err := tracing.WorkflowStep(ctx, "load_configuration", func(ctx context.Context) (*appconfig.Config, error) {
		return appconfig.FromRemoteApp(ctx, app.Name)
	})
	if err != nil {
		return tracing.MachineFailureSite(ctx, "secrets.config", fmt.Errorf("error loading appv2 config: %w", err))
	}
	ctx = appconfig.WithConfig(ctx, cfg)

	md, err := newMachineDeployment(ctx, deploy.MachineDeploymentArgs{
		App:              app,
		RestartOnly:      true,
		SawLaunchMachine: args.sawLaunchMachine || len(machines) > 0 || cfg.SawLaunchMachine,
		SkipHealthChecks: args.Detach,
		SkipDNSChecks:    args.Detach || !args.CheckDNS,
		IgnoreYesFlag:    args.IgnoreYes,
	})
	if err != nil {
		var noRelease *deploy.NoCurrentReleaseError
		if errors.As(err, &noRelease) && noRelease.NoLaunchMachines {
			err = noLaunchMachinesError(app.Name)
		}
		sentry.CaptureExceptionWithFlapsAppInfo(ctx, err, "secrets", app)

		return tracing.MachineFailureSite(ctx, "secrets.plan", err)
	}

	err = tracing.WorkflowPhase(ctx, "rollout_secrets", md.DeployMachinesApp)
	if err != nil {
		sentry.CaptureExceptionWithFlapsAppInfo(ctx, err, "secrets", app)
	}

	return err
}

// noLaunchMachinesError says how to apply a saved change to an app that has
// no usable release to redeploy and no Machines that fly secrets updates.
func noLaunchMachinesError(appName string) error {
	return flyerr.Expected(flyerr.GenericErr{
		Err:      "the app has no Machines managed by Fly Launch to update",
		Descript: "The app has no usable release to redeploy, and fly secrets doesn't update other Machines, such as those made with 'fly machine run'.",
		Suggest: fmt.Sprintf("To apply the change to one of those Machines, run 'fly machine update <machine-id> --app %s --yes'. "+
			"Add --skip-start to keep a stopped Machine stopped. "+
			"Machines that 'fly deploy' creates will also use it.", appName),
	})
}

// updateError describes a failed appsecrets.Update. When the secrets changed
// remotely and only saving their version locally failed, it says so, and says
// that no deployment followed, instead of reading as a failed update.
func updateError(err error) error {
	var saveErr *appsecrets.VersionSaveError
	if errors.As(err, &saveErr) {
		return fmt.Errorf("secrets were updated remotely, but saving their version locally failed, so no deployment was started: %w", err)
	}

	return fmt.Errorf("update secrets: %w", err)
}
