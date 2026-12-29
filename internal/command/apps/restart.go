package apps

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/completion"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/machine"
)

func newRestart() *cobra.Command {
	const (
		long = `Restart every started Fly Launch Machine in an app, one at a time, waiting
for each to start and pass its health checks unless --skip-health-checks is
set. Stopped and suspended Machines are left alone, and so are release
command and console Machines and those created outside Fly Launch, such as
with ` + "`fly machine run`" + `.

Pass the app name as an argument; without one, the app comes from FLY_APP or
fly.toml (this command has no --app flag). Postgres apps are refused: use
` + "`fly postgres restart`" + ` for those. To restart specific Machines or those
outside Fly Launch, use ` + "`fly machine restart`" + `.`
		short = "Restart an app's running Machines"
		usage = "restart <app name>"
	)

	cmd := command.New(usage, short, long, runRestart,
		command.RequireSession,
		command.LoadAppNameIfPresentNoFlag,
		func(ctx context.Context) (context.Context, error) {
			if name := flag.FirstArg(ctx); name != "" {
				ctx = appconfig.WithNameSource(ctx, name, "command argument")
			}
			return ctx, nil
		},
	)
	cmd.Args = cobra.MaximumNArgs(1)

	// Note -
	flag.Add(cmd,
		flag.Bool{
			Name:        "force-stop",
			Description: "Performs a force stop against the target Machine",
			Default:     false,
		},
		flag.Bool{
			Name:        "skip-health-checks",
			Description: "Restarts app without waiting for health checks",
			Default:     false,
		},
	)

	cmd.ValidArgsFunction = completion.Adapt(completion.CompleteApps)

	return cmd
}

func runRestart(ctx context.Context) error {
	appName := appconfig.NameFromContext(ctx)
	if appName == "" {
		return errors.New("no app name was provided, and none is available from the environment or fly.toml")
	}

	app, err := flapsutil.ClientFromContext(ctx).GetApp(ctx, appName)
	if err != nil {
		return err
	}

	if flapsutil.IsPostgresApp(app) {
		return fmt.Errorf("postgres apps should use `fly pg restart` instead")
	}

	ctx, err = BuildContextForApp(ctx, app)
	if err != nil {
		return err
	}

	return runMachinesRestart(ctx, app)
}

func runMachinesRestart(ctx context.Context, app *flaps.App) error {
	input := &fly.RestartMachineInput{
		ForceStop:        flag.GetBool(ctx, "force-stop"),
		SkipHealthChecks: flag.GetBool(ctx, "skip-health-checks"),
	}

	// Rolling restart against exclusively the machines managed by the Apps platform
	flapsClient := flapsutil.ClientFromContext(ctx)

	machines, _, err := flapsClient.ListFlyAppsMachines(ctx, app.Name)
	if err != nil {
		return err
	}

	machines, releaseFunc, err := machine.AcquireLeases(ctx, app.Name, machines)
	defer releaseFunc()
	if err != nil {
		return err
	}

	for _, m := range machines {
		// Restart only if started
		// If you change this condition ensure standby machines aren't started when not running
		if m.State != fly.MachineStateStarted {
			continue
		}

		if err := machine.Restart(ctx, app.Name, m, input, m.LeaseNonce); err != nil {
			return err
		}
	}

	return nil
}
