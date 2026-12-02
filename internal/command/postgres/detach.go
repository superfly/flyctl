package postgres

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/flypg"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/appsecrets"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/apps"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	mach "github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/iostreams"
)

func newDetach() *cobra.Command {
	const (
		short = "Detach a Fly Postgres cluster from an app"
		long  = `Detach a Fly Postgres cluster from an app. Pass the Postgres app's name as
the argument; the consuming app comes from --app, FLY_APP or fly.toml.

You pick which attachment to remove from a list, so this needs a terminal.
The attachment's database user is deleted from the cluster and its
connection string secret is removed from the app. The app isn't redeployed,
so its running Machines keep a connection string for the deleted user; run
` + "`fly secrets deploy`" + ` or ` + "`fly deploy`" + ` to remove it from them. The database
itself and its data are kept.`
		usage = "detach <POSTGRES APP>"
	)

	cmd := command.New(usage, short, long, runDetach,
		command.RequireSession,
		command.RequireAppName,
	)

	cmd.Args = cobra.ExactArgs(1)

	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.YesNoop(),
	)

	return cmd
}

func runDetach(ctx context.Context) error {
	var (
		pgAppName = flag.FirstArg(ctx)
		appName   = appconfig.NameFromContext(ctx)
	)

	appFlapsClient := flapsutil.ClientFromContext(ctx)

	app, err := appFlapsClient.GetApp(ctx, appName)
	if err != nil {
		return err
	}

	pgApp, err := appFlapsClient.GetApp(ctx, pgAppName)
	if err != nil {
		return fmt.Errorf("get postgres app: %w", err)
	}

	ctx, err = apps.BuildContextForApp(ctx, pgApp)
	if err != nil {
		return err
	}

	return runMachineDetach(ctx, appFlapsClient, app, pgApp)
}

func runMachineDetach(ctx context.Context, appFlapsClient flapsutil.FlapsClient, app *flaps.App, pgApp *flaps.App) error {
	var (
		MinPostgresHaVersion         = "0.0.19"
		MinPostgresFlexVersion       = "0.0.3"
		MinPostgresStandaloneVersion = "0.0.7"
	)

	machines, err := mach.ListActive(ctx, pgApp.Name)
	if err != nil {
		return fmt.Errorf("machines could not be retrieved %w", err)
	}

	if err := hasRequiredVersionOnMachines(pgApp.Name, machines, MinPostgresHaVersion, MinPostgresFlexVersion, MinPostgresStandaloneVersion); err != nil {
		return err
	}

	if len(machines) == 0 {
		return fmt.Errorf("no 6pn ips founds for %s app", pgApp.Name)
	}

	leader, err := pickLeader(ctx, machines)
	if err != nil {
		return err
	}

	return detachAppFromPostgres(ctx, leader.PrivateIP, appFlapsClient, app, pgApp)
}

// TODO - This process needs to be re-written to suppport non-interactive terminals.
func detachAppFromPostgres(ctx context.Context, leaderIP string, appFlapsClient flapsutil.FlapsClient, app *flaps.App, pgApp *flaps.App) error {
	var (
		client = flyutil.ClientFromContext(ctx)
		dialer = agent.DialerFromContext(ctx)
		io     = iostreams.FromContext(ctx)
	)

	// The GraphQL app ID is the app name.
	attachments, err := client.ListPostgresClusterAttachments(ctx, app.Name, pgApp.Name)
	if err != nil {
		return err
	}

	if len(attachments) == 0 {
		return fmt.Errorf("no attachments found")
	}

	selected := 0
	msg := "Select the attachment that you would like to detach (Database will remain intact): "
	options := []string{}
	for _, opt := range attachments {
		str := fmt.Sprintf("PG Database: %s, PG User: %s, Environment variable: %s",
			opt.DatabaseName,
			opt.DatabaseUser,
			opt.EnvironmentVariableName,
		)
		options = append(options, str)
	}
	if err = prompt.Select(ctx, &selected, msg, "", options...); err != nil {
		if prompt.IsNonInteractive(err) {
			return prompt.NonInteractiveError("can't pick which attachment to detach when not running interactively: fly postgres detach has no flag for it, so run it in a terminal")
		}

		return err
	}

	targetAttachment := attachments[selected]

	pgclient := flypg.NewFromInstance(leaderIP, dialer)

	// Remove user if exists
	exists, err := pgclient.UserExists(ctx, targetAttachment.DatabaseUser)
	if err != nil {
		return err
	}
	if exists {
		err := pgclient.DeleteUser(ctx, targetAttachment.DatabaseUser)
		if err != nil {
			return fmt.Errorf("error running user-delete: %w", err)
		}
	}

	// Remove secret from consumer app.
	err = appsecrets.Update(ctx, appFlapsClient, app.Name, nil, []string{targetAttachment.EnvironmentVariableName})
	if err != nil {
		return err
	}
	fmt.Fprintf(io.Out, "Secret %q was scheduled to be removed from app %s\n",
		targetAttachment.EnvironmentVariableName,
		app.Name,
	)

	input := fly.DetachPostgresClusterInput{
		AppID:                       app.Name,
		PostgresClusterId:           pgApp.Name,
		PostgresClusterAttachmentId: targetAttachment.ID,
	}

	if err := client.DetachPostgresCluster(ctx, input); err != nil {
		return err
	}
	fmt.Fprintln(io.Out, "Detach completed successfully!")

	return nil
}
