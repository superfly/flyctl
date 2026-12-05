package machine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

func newLeases() *cobra.Command {
	const (
		short = "Manage machine leases"
		long  = `View and clear Fly Machine leases. fly takes a lease on a machine while
it changes it, so two commands don't change the same machine at once. A
lease left behind by an interrupted command can make later commands wait
or fail to obtain a lease; find it with ` + "`fly machine leases view`" + ` and
remove it with
` + "`fly machine leases clear`" + `.`
		usage = "leases <command>"
	)

	cmd := command.New(usage, short, long, nil)

	cmd.Aliases = []string{"lease"}

	cmd.Args = cobra.NoArgs

	cmd.AddCommand(
		newLeaseView(),
		newLeaseClear(),
	)

	return cmd
}

func newLeaseView() *cobra.Command {
	const (
		short = "View machine leases"
		long  = `Show the current lease on one or more Fly Machines: its nonce, status, owner
and expiry. Machines without a lease are left out. Pass machine IDs as
arguments; the app is looked up from the first ID unless ` + "`--app`" + `, ` + "`FLY_APP`" + `
or ` + "`fly.toml`" + ` sets it. With no IDs, you pick machines of the app from a list
in a terminal; without a terminal, IDs are required.`
		usage = "view [machine-id]"
	)

	cmd := command.New(usage, short, long, runLeaseView,
		command.RequireSession,
		command.LoadAppNameIfPresent,
	)

	cmd.Args = cobra.ArbitraryArgs

	flag.Add(
		cmd,
		flag.App(),
		flag.AppConfig(),
		flag.JSONOutput(),
		selectFlag,
	)

	return cmd
}

func newLeaseClear() *cobra.Command {
	const (
		short = "Clear machine leases"
		long  = `Release the current lease on one or more Fly Machines, whoever holds it,
without a confirmation prompt. Use this when an interrupted command left a
lease behind. Pass machine IDs as arguments; the app is looked up from the
first ID unless ` + "`--app`" + `, ` + "`FLY_APP`" + ` or ` + "`fly.toml`" + ` sets it. With no IDs, you
pick machines of the app from a list in a terminal; without a terminal, IDs
are required.

Check leases first with ` + "`fly machine leases view`" + `.`
		usage = "clear [machine-id]"
	)

	cmd := command.New(usage, short, long, runLeaseClear,
		command.RequireSession,
		command.LoadAppNameIfPresent,
	)

	cmd.Args = cobra.ArbitraryArgs

	flag.Add(
		cmd,
		flag.App(),
		flag.AppConfig(),
		selectFlag,
		flag.YesNoop(),
	)

	return cmd
}

func runLeaseView(ctx context.Context) (err error) {
	var (
		io   = iostreams.FromContext(ctx)
		args = flag.Args(ctx)
		cfg  = config.FromContext(ctx)
	)

	machines, ctx, err := selectManyMachines(ctx, args)
	if err != nil {
		return err
	}
	flapsClient := flapsutil.ClientFromContext(ctx)

	// appName is added to context by selectManyMachines
	appName := appconfig.NameFromContext(ctx)

	leases := make(map[string]*fly.MachineLease)

	for _, machine := range machines {
		lease, err := flapsClient.FindLease(ctx, appName, machine.ID)
		if err != nil {
			if strings.Contains(err.Error(), " lease not found") {
				continue
			}

			return err
		}
		if lease == nil {
			continue
		}

		leases[machine.ID] = lease
	}

	if cfg.JSONOutput {
		return render.JSON(io.Out, leases)
	}

	rows := [][]string{}

	for machine, lease := range leases {
		if lease.Data == nil {
			continue
		}
		expires := time.Unix(lease.Data.ExpiresAt, 0).Format(time.RFC3339)

		rows = append(rows, []string{
			machine,
			lease.Data.Nonce,
			lease.Status,
			lease.Data.Owner,
			expires,
		})
	}

	if len(rows) == 0 {
		fmt.Fprintln(io.Out, "No leases found")

		return nil
	}

	_ = render.Table(io.Out, "", rows, "Machine", "Nonce", "Status", "Owner", "Expires")

	return
}

func runLeaseClear(ctx context.Context) (err error) {
	var (
		io   = iostreams.FromContext(ctx)
		args = flag.Args(ctx)
	)

	machineIDs, ctx, err := selectManyMachineIDs(ctx, args)
	if err != nil {
		return err
	}
	flapsClient := flapsutil.ClientFromContext(ctx)

	// appName is added to context by selectManyMachineIDs
	appName := appconfig.NameFromContext(ctx)

	for _, machineID := range machineIDs {
		lease, err := flapsClient.FindLease(ctx, appName, machineID)
		if err != nil {
			if strings.Contains(err.Error(), " lease not found") {
				continue
			}

			return err
		}
		if lease == nil || lease.Data == nil || lease.Data.Nonce == "" {
			continue
		}
		fmt.Fprintf(io.Out, "clearing lease for machine %s\n", machineID)

		if err := flapsClient.ReleaseLease(ctx, appName, machineID, lease.Data.Nonce); err != nil {
			return err
		}
	}
	fmt.Fprintln(io.Out, "Lease(s) cleared")

	return
}
