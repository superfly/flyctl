package machine

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	tracecmd "github.com/superfly/flyctl/internal/command/trace"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

func newMachineExec() *cobra.Command {
	const (
		short = "Execute a command on a machine"
		long  = `Run a single command on a Fly Machine through the Machines API and print
its output when it finishes. Pass the command as one quoted argument, after
an optional machine ID. This isn't an interactive session; for a shell, use
` + "`fly ssh console`" + `.

With no machine ID, you pick a machine of the app from a list in a
terminal; without a terminal, the ID is required. fly exits with the
command's exit code, and prints it when it isn't zero. Use ` + "`--json`" + ` to get
the exit code, stdout and stderr as fields.`
		usage = "exec [machine-id] <command>"
	)

	cmd := command.New(usage, short, long, runMachineExec,
		command.RequireSession,
		command.LoadAppNameIfPresent,
	)

	flag.Add(
		cmd,
		flag.App(),
		flag.AppConfig(),
		flag.JSONOutput(),
		selectFlag,
		flag.Int{
			Name:        "timeout",
			Description: "Timeout in seconds",
		},
		flag.String{
			Name:        "container",
			Description: "Container to run the command in",
		},
		flag.Bool{
			Name:        "no-container",
			Description: "Run the command on the machine itself rather than in one of its containers",
		},
	)

	cmd.Args = cobra.RangeArgs(1, 2)

	return cmd
}

func runMachineExec(ctx context.Context) (err error) {
	var (
		args   = flag.Args(ctx)
		io     = iostreams.FromContext(ctx)
		config = config.FromContext(ctx)

		machineID     string
		haveMachineID bool
		command       string
	)

	if len(args) == 2 {
		machineID = args[0]
		haveMachineID = true
		command = args[1]
	} else {
		command = args[0]
	}

	container := flag.GetString(ctx, "container")
	noContainer := flag.GetBool(ctx, "no-container")

	if container != "" && noContainer {
		return errors.New("--container and --no-container are mutually exclusive")
	}

	current, ctx, err := selectOneMachine(ctx, "", machineID, haveMachineID)
	if err != nil {
		return err
	}
	flapsClient := flapsutil.ClientFromContext(ctx)

	// appName is added to context by selectOneMachine
	appName := appconfig.NameFromContext(ctx)

	timeout := flag.GetInt(ctx, "timeout")

	in := &fly.MachineExecRequest{
		Cmd:       command,
		Container: container,
		Machine:   noContainer,
		Timeout:   timeout,
	}

	out, err := flapsClient.Exec(ctx, appName, current.ID, in)
	if err != nil {
		return fmt.Errorf("could not exec command on machine %s: %w", current.ID, err)
	}

	if config.JSONOutput {
		if err := render.JSON(io.Out, out); err != nil {
			return err
		}

		return exitStatus(out.ExitCode)
	}

	if out.ExitCode != 0 {
		fmt.Fprintf(io.Out, "Exit code: %d\n", out.ExitCode)
	}

	if out.StdOut != "" {
		fmt.Fprint(io.Out, out.StdOut)
	}
	if out.StdErr != "" {
		fmt.Fprint(io.ErrOut, out.StdErr)
	}

	return exitStatus(out.ExitCode)
}

// exitStatus makes fly exit with the remote command's status, without
// printing another error.
func exitStatus(code int32) error {
	if code == 0 {
		return nil
	}

	return &tracecmd.ExitError{Code: int(code)}
}
