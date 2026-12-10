package machine

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	mach "github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/iostreams"
)

func newDestroy() *cobra.Command {
	const (
		short = "Destroy Fly Machines"
		long  = `Permanently destroy one or more Fly Machines. This can't be undone. Pass
machine IDs as arguments; the app is looked up from the first ID unless
` + "`--app`" + `, ` + "`FLY_APP`" + ` or ` + "`fly.toml`" + ` sets it. With no IDs, you pick one machine
of the app from a list in a terminal; without a terminal, IDs are required.
There's no confirmation prompt, except with ` + "`--image`" + `.

A machine must be stopped or suspended first, unless you pass ` + "`--force`" + `,
which kills a running machine. Stop machines with ` + "`fly machine stop`" + `.

With ` + "`--image`" + `, every machine of the app running that image is destroyed
after you confirm, stopped ones included, except release command and console
machines; without a terminal, pass ` + "`--yes`" + ` to confirm. Without ` + "`--force`" + `,
it refuses up front if any match is running. Without ` + "`--image`" + `, or if a
machine starts after that check, the command stops at the first machine it
can't destroy, which leaves the remaining ones in place.`
		usage = "destroy [flags] ID ID ..."
	)

	cmd := command.New(usage, short, long, runMachineDestroy,
		command.RequireSession,
		command.LoadAppNameIfPresent,
	)

	cmd.Aliases = []string{"remove", "rm"}

	flag.Add(
		cmd,
		flag.App(),
		flag.AppConfig(),
		selectFlag,
		flag.Bool{
			Name:        "force",
			Shorthand:   "f",
			Description: "force kill machine regardless of current state",
		},
		flag.String{
			Name:        "image",
			Shorthand:   "i",
			Description: "Remove all machines matching this image reference exactly as shown in 'fly machine list' (including any '(vN)' version suffix)",
		},
		flag.Yes(),
	)

	cmd.Args = cobra.ArbitraryArgs

	return cmd
}

func runMachineDestroy(ctx context.Context) (err error) {
	image := strings.TrimSpace(flag.GetString(ctx, "image"))

	if image != "" && appconfig.NameFromContext(ctx) == "" {
		return fmt.Errorf("--image requires --app flag or must be run from app directory")
	}

	var machinesToBeDeleted []*fly.Machine

	switch {
	case image != "":
		machines, err := flapsutil.ClientFromContext(ctx).ListActive(ctx, appconfig.NameFromContext(ctx))
		if err != nil {
			return err
		}

		var ids []string
		for _, machine := range machines {
			if machine.ImageRefWithVersion() == image {
				machinesToBeDeleted = append(machinesToBeDeleted, machine)
				ids = append(ids, machine.ID)
			}
		}

		// Check every machine before destroying any, so a running one
		// without --force doesn't stop the run halfway.
		if !flag.GetBool(ctx, "force") {
			for _, m := range machinesToBeDeleted {
				if err := checkDestroyable(m, false); err != nil {
					return fmt.Errorf("%w; nothing was destroyed", err)
				}
			}
		}

		summary := fmt.Sprintf("%d Machines (%s) will be destroyed", len(machinesToBeDeleted), strings.Join(ids, ","))
		if flag.GetYes(ctx) {
			if len(machinesToBeDeleted) > 0 {
				fmt.Fprintln(iostreams.FromContext(ctx).ErrOut, summary)
			}
		} else {
			confirmed, err := prompt.Confirm(ctx, summary+", continue?")
			if prompt.IsNonInteractive(err) {
				return prompt.NonInteractiveError("--yes must be passed to destroy machines by --image when not running interactively")
			}
			if err != nil {
				return err
			}
			if !confirmed {
				return nil
			}
		}

	case len(flag.Args(ctx)) == 0:
		machine, newCtx, err := selectOneMachine(ctx, "", "", false)
		if err != nil {
			return err
		}
		ctx = newCtx
		machinesToBeDeleted = append(machinesToBeDeleted, machine)

	default:
		machines, newCtx, err := selectManyMachines(ctx, flag.Args(ctx))
		if err != nil {
			return err
		}
		ctx = newCtx
		machinesToBeDeleted = append(machinesToBeDeleted, machines...)
	}

	if len(machinesToBeDeleted) == 0 {
		fmt.Fprint(iostreams.FromContext(ctx).Out, "No machine to destroy, exiting\n")

		return nil
	}

	appName := appconfig.NameFromContext(ctx)

	machines, release, err := mach.AcquireLeases(ctx, appName, machinesToBeDeleted)
	defer release()
	if err != nil {
		return err
	}

	for _, machine := range machines {
		err = singleDestroyRun(ctx, machine)
		if err != nil {
			return err
		}
	}

	return nil
}

func singleDestroyRun(ctx context.Context, machine *fly.Machine) error {
	var (
		out   = iostreams.FromContext(ctx).Out
		force = flag.GetBool(ctx, "force")
	)

	appName := appconfig.NameFromContext(ctx)

	// This is used for the deletion hook below.
	app, err := flapsutil.ClientFromContext(ctx).GetApp(ctx, appName)
	if err != nil {
		return fmt.Errorf("could not get app '%s': %w", appName, err)
	}

	err = Destroy(ctx, app.Name, machine, force)
	if err != nil {
		return err
	}

	fmt.Fprintf(out, "%s has been destroyed\n", machine.ID)

	return nil
}

// checkDestroyable returns why machine can't be destroyed in its state, or nil.
func checkDestroyable(machine *fly.Machine, force bool) error {
	switch machine.State {
	case "stopped", "suspended", "archived":
		return nil
	case "destroyed":
		return fmt.Errorf("machine %s has already been destroyed", machine.ID)
	case "started":
		if !force {
			return fmt.Errorf("machine %s currently started, either stop first or use --force flag", machine.ID)
		}
	default:
		if !force {
			return fmt.Errorf("machine %s is in a %s state and cannot be destroyed since it is not stopped, suspended or archived, either stop first or use --force flag", machine.ID, machine.State)
		}
	}

	return nil
}

func Destroy(ctx context.Context, appName string, machine *fly.Machine, force bool) error {
	var (
		out         = iostreams.FromContext(ctx).Out
		flapsClient = flapsutil.ClientFromContext(ctx)

		input = fly.RemoveMachineInput{
			ID:   machine.ID,
			Kill: force,
		}
	)

	if err := checkDestroyable(machine, force); err != nil {
		return err
	}
	fmt.Fprintf(out, "machine %s was found and is currently in %s state, attempting to destroy...\n", machine.ID, machine.State)

	err := flapsClient.Destroy(ctx, appName, input, machine.LeaseNonce)
	if err != nil {
		if err := rewriteMachineNotFoundErrors(ctx, err, machine.ID); err != nil {
			return err
		}

		return fmt.Errorf("could not destroy machine %s: %w", machine.ID, err)
	}

	// Best effort post-deletion hook.
	runOnDeletionHook(ctx, appName, machine)

	return nil
}
