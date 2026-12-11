package machine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	mach "github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/iostreams"
)

func newStop() *cobra.Command {
	const (
		short = "Stop one or more Fly Machines"
		long  = `Stop one or more Fly Machines. Pass machine IDs as arguments; the app is
looked up from the first ID unless ` + "`--app`" + `, ` + "`FLY_APP`" + ` or ` + "`fly.toml`" + ` sets it.
With no IDs, you pick machines of the app from a list in a terminal; without
a terminal, IDs are required.

Each machine gets ` + "`--signal`" + ` and is killed if it hasn't exited after
` + "`--timeout`" + ` seconds. Without them, the machine's configured stop signal and
kill timeout apply (` + "`kill_signal`" + ` and ` + "`kill_timeout`" + ` in ` + "`fly.toml`" + `), and
the signal is SIGINT if none is set. The command doesn't wait for machines to
reach the stopped state unless you set ` + "`--wait-timeout`" + `, which waits at most
60 seconds for each machine. Start them again with ` + "`fly machine start`" + `.`

		usage = "stop [<id>...]"
	)

	cmd := command.New(usage, short, long, runMachineStop,
		command.RequireSession,
		command.LoadAppNameIfPresent,
	)

	cmd.Args = cobra.ArbitraryArgs

	flag.Add(
		cmd,
		flag.App(),
		flag.AppConfig(),
		selectFlag,
		flag.String{
			Name:        "signal",
			Shorthand:   "s",
			Description: "Override the Machine's configured stop signal (SIGINT if none is configured)",
		},
		flag.Int{
			Name:        "timeout",
			Description: "Seconds to wait before sending SIGKILL to the machine",
		},
		flag.Duration{
			Name:        "wait-timeout",
			Shorthand:   "w",
			Description: "Time duration to wait for individual machines to transition states and become stopped.",
			Default:     0 * time.Second,
		},
	)

	return cmd
}

func runMachineStop(ctx context.Context) (err error) {
	var (
		io      = iostreams.FromContext(ctx)
		args    = flag.Args(ctx)
		signal  = flag.GetString(ctx, "signal")
		timeout = flag.GetInt(ctx, "timeout")
	)

	machines, ctx, err := selectManyMachines(ctx, args)
	if err != nil {
		return err
	}

	// appName is added to context by selectManyMachines
	appName := appconfig.NameFromContext(ctx)

	machines, release, err := mach.AcquireLeases(ctx, appName, machines)
	defer release()
	if err != nil {
		return err
	}

	for _, machine := range machines {
		fmt.Fprintf(io.Out, "Sending kill signal to machine %s...\n", machine.ID)

		if err = Stop(ctx, appName, machine, signal, timeout); err != nil {
			return
		}
		fmt.Fprintf(io.Out, "%s has been successfully stopped\n", machine.ID)
	}

	return
}

func Stop(ctx context.Context, appName string, machine *fly.Machine, signal string, timeout int) (err error) {
	machineStopInput := fly.StopMachineInput{
		ID:     machine.ID,
		Signal: strings.ToUpper(signal),
	}

	if timeout > 0 {
		machineStopInput.Timeout = fly.Duration{Duration: time.Duration(timeout) * time.Second}
	}

	waitTimeout := flag.GetDuration(ctx, "wait-timeout")

	client := flapsutil.ClientFromContext(ctx)
	err = client.Stop(ctx, appName, machineStopInput, machine.LeaseNonce)
	if err != nil {
		if err := rewriteMachineNotFoundErrors(ctx, err, machine.ID); err != nil {
			return err
		}

		return fmt.Errorf("could not stop machine %s: %w", machine.ID, err)
	}

	if waitTimeout != 0 {
		machineID := machine.ID // machine is nil if Get fails
		machine, err := client.Get(ctx, appName, machineID)
		if err != nil {
			return fmt.Errorf("could not get machine %s to wait for stop: %w", machineID, err)
		}
		err = client.Wait(ctx, appName, machine.ID, flaps.WithWaitStates("stopped"), flaps.WithWaitVersion(mach.WaitVersion(machine)), flaps.WithWaitTimeout(waitTimeout))
		if err != nil {
			return fmt.Errorf("machine %s did not stop within the wait timeout: %w", machine.ID, err)
		}
	}

	return
}
