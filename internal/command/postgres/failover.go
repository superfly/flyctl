package postgres

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/avast/retry-go/v4"
	"github.com/docker/docker/pkg/ioutils"
	"github.com/mattn/go-colorable"
	"github.com/spf13/cobra"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/flypg"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/apps"
	"github.com/superfly/flyctl/internal/command/ssh"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	mach "github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/internal/watch"
	"github.com/superfly/flyctl/iostreams"
)

func newFailover() *cobra.Command {
	const (
		short = "Fail over to a new primary"
		long  = `Make a replica the new primary of a Fly Postgres cluster. The Postgres app
comes from --app, FLY_APP or fly.toml. There's no confirmation prompt.

The cluster needs more than one machine, and clusters managed by repmgr
(Flex) need at least three. For Flex clusters, the new primary comes from
the primary region unless --allow-secondary-region allows another region.
The command fails if no machine currently reports itself as the primary,
even with --force. --force affects only Flex clusters, where it passes -F to
the ` + "`repmgr standby promote`" + ` run on the new primary.`
		usage = "failover"
	)

	cmd := command.New(usage, short, long, runFailover,
		command.RequireSession,
		command.RequireAppName,
	)

	flag.Add(
		cmd,
		flag.App(),
		flag.AppConfig(),
		flag.Bool{
			Name:        "force",
			Description: "On Flex clusters, pass -F to repmgr standby promote. Doesn't help when there is no primary",
			Default:     false,
		},
		flag.Bool{
			Name:        "allow-secondary-region",
			Description: "Allow failover to a machine in a secondary region. This is useful when the primary region is unavailable, but the secondary region is still healthy. This is only available for flex machines.",
			Default:     false,
		},
	)

	return cmd
}

func runFailover(ctx context.Context) (err error) {
	var (
		MinPostgresHaVersion         = "0.0.20"
		MinPostgresFlexVersion       = "0.0.3"
		MinPostgresStandaloneVersion = "0.0.7"

		io      = iostreams.FromContext(ctx)
		appName = appconfig.NameFromContext(ctx)
	)

	app, err := flapsutil.ClientFromContext(ctx).GetApp(ctx, appName)
	if err != nil {
		return fmt.Errorf("get app: %w", err)
	}

	if !flapsutil.IsPostgresApp(app) {
		return fmt.Errorf("app %s is not a Postgres app", app.Name)
	}

	org, err := uiexutil.AppOrganization(ctx, app)
	if err != nil {
		return err
	}

	ctx, err = apps.BuildContextForApp(ctx, app)
	if err != nil {
		return err
	}

	machines, releaseFunc, err := mach.AcquireAllLeases(ctx, appName)
	defer releaseFunc()
	if err != nil {
		return fmt.Errorf("machines could not be retrieved %w", err)
	}

	if err := hasRequiredVersionOnMachines(app.Name, machines, MinPostgresHaVersion, MinPostgresFlexVersion, MinPostgresStandaloneVersion); err != nil {
		return err
	}

	// You can not failerover for single node postgres
	if len(machines) <= 1 {
		return fmt.Errorf("failover is not available for standalone postgres")
	}

	leader, err := pickLeader(ctx, machines)
	if err != nil {
		return err
	}

	if IsFlex(leader) {
		force := flag.GetBool(ctx, "force")
		allowSecondaryRegion := flag.GetBool(ctx, "allow-secondary-region")

		if failoverErr := flexFailover(ctx, machines, app, org, force, allowSecondaryRegion); failoverErr != nil {
			if err := handleFlexFailoverFail(ctx, app, machines); err != nil {
				fmt.Fprintf(io.ErrOut, "Failed to handle failover failure, please manually configure PG cluster primary")
			}

			return fmt.Errorf("Failed to run failover: %s", failoverErr)
		} else {
			return nil
		}
	}

	flapsClient := flapsutil.ClientFromContext(ctx)

	dialer := agent.DialerFromContext(ctx)

	pgclient := flypg.NewFromInstance(leader.PrivateIP, dialer)
	fmt.Fprintf(io.Out, "Performing a failover\n")
	if err := pgclient.Failover(ctx); err != nil {
		return fmt.Errorf("failed to trigger failover %w", err)
	}

	// Wait until the leader lost its role
	if err := retry.Do(
		func() error {
			var err error
			leader, err = flapsClient.Get(ctx, app.Name, leader.ID)
			if err != nil {
				return err
			} else if machineRole(leader) == "leader" {
				return fmt.Errorf("%s hasn't lost its leader role", leader.ID)
			}

			return nil
		},
		retry.Context(ctx), retry.Attempts(30), retry.Delay(1*time.Second), retry.DelayType(retry.FixedDelay),
	); err != nil {
		return err
	}

	// wait for health checks to pass
	if err := watch.MachinesChecks(ctx, app.Name, machines); err != nil {
		return fmt.Errorf("failed to wait for health checks to pass: %w", err)
	}

	fmt.Fprintf(io.Out, "Failover complete\n")

	return
}

func flexFailover(ctx context.Context, machines []*fly.Machine, app *flaps.App, org *uiex.Organization, force, allowSecondaryRegion bool) error {
	if len(machines) < 3 {
		return fmt.Errorf("Not enough machines to meet quorum requirements")
	}

	io := iostreams.FromContext(ctx)

	oldLeader, err := pickLeader(ctx, machines)
	if err != nil {
		return err
	}

	fmt.Fprintf(io.Out, "Performing a failover\n")

	primaryRegion := ""
	primaryCandidates := make([]*fly.Machine, 0)
	secondaryCandidates := make([]*fly.Machine, 0)

	for _, machine := range machines {
		machinePrimaryRegion, ok := machine.Config.Env["PRIMARY_REGION"]
		if !ok || machinePrimaryRegion == "" {
			//  Handle case where PRIMARY_REGION hasn't been set, or is empty.
			return fmt.Errorf("Machine %s does not have a primary region configured", machine.ID)
		}

		if primaryRegion == "" {
			primaryRegion = machinePrimaryRegion
		}

		// Ignore any machines residing outside of the primary region
		if primaryRegion != machinePrimaryRegion {
			return fmt.Errorf("Machines don't agree on a primary region. Cannot safely perform a failover until that's fixed")
		}

		// We don't need to consider the existing leader here.
		if machine == oldLeader {
			continue
		}

		// Ignore any machines residing outside of the primary region
		if primaryRegion == machine.Region {
			primaryCandidates = append(primaryCandidates, machine)
		} else {
			secondaryCandidates = append(secondaryCandidates, machine)
		}
	}

	if primaryRegion == "" {
		return fmt.Errorf("Could not find primary region for app")
	}

	newLeader, err := pickNewLeader(ctx, app, org, primaryCandidates, secondaryCandidates, allowSecondaryRegion)
	if err != nil {
		return err
	}

	// Stop the leader
	fmt.Println("Stopping current leader... ", oldLeader.ID)
	machineStopInput := fly.StopMachineInput{
		ID:     oldLeader.ID,
		Signal: "SIGINT",
	}

	flapsClient := flapsutil.ClientFromContext(ctx)
	err = flapsClient.Stop(ctx, app.Name, machineStopInput, oldLeader.LeaseNonce)
	if err != nil {
		return fmt.Errorf("could not stop pg leader %s: %w", oldLeader.ID, err)
	}

	fmt.Println("Starting new leader")
	_, err = flapsClient.Start(ctx, app.Name, newLeader.ID, newLeader.LeaseNonce)
	if err != nil {
		return err
	}

	cmd := "repmgr standby promote --siblings-follow -f /data/repmgr.conf"
	if force {
		cmd += " -F"
	}

	fmt.Println("Promoting new leader... ", newLeader.ID)
	err = ssh.SSHConnect(&ssh.SSHParams{
		Ctx:      ctx,
		Org:      org,
		App:      app.Name,
		Username: "postgres",
		Dialer:   agent.DialerFromContext(ctx),
		Cmd:      cmd,
		Stdout:   ioutils.NewWriteCloserWrapper(colorable.NewColorableStdout(), func() error { return nil }),
		Stderr:   ioutils.NewWriteCloserWrapper(colorable.NewColorableStderr(), func() error { return nil }),
		Stdin:    nil,
	}, newLeader.PrivateIP)
	if err != nil {
		return fmt.Errorf("failed to promote machine %s: %s", newLeader.ID, err)
	}

	fmt.Println("Waiting 30 seconds for the old leader to stop...")
	err = flapsClient.Wait(ctx, app.Name, oldLeader.ID, flaps.WithWaitStates("stopped"), flaps.WithWaitTimeout(time.Second*30))
	if err != nil {
		return err
	}

	// Restart the old leader
	fmt.Fprintf(io.Out, "Restarting old leader... %s\n", oldLeader.ID)
	mach, err := startFlexMachine(ctx, app.Name, oldLeader.ID, oldLeader.LeaseNonce)
	if err != nil {
		return fmt.Errorf("failed to start machine %s: %s", oldLeader.ID, err)
	}
	if mach != nil && mach.Status == "error" {
		return fmt.Errorf("old leader %s could not be started: %s", oldLeader.ID, mach.Message)
	}

	fmt.Printf("Waiting for leadership to swap to %s...\n", newLeader.ID)
	if err := retry.Do(
		func() error {
			oldLeader, err = flapsClient.Get(ctx, app.Name, newLeader.ID)
			if err != nil {
				return err
			}

			if isLeader(oldLeader) {
				return nil
			} else {
				return fmt.Errorf("Machine %s never became the leader", newLeader.ID)
			}
		},
		retry.Context(ctx), retry.Attempts(60), retry.Delay(time.Second), retry.DelayType(retry.FixedDelay),
	); err != nil {
		return err
	}

	// wait for health checks to pass
	if err := watch.MachinesChecks(ctx, app.Name, machines); err != nil {
		return fmt.Errorf("failed to wait for health checks to pass: %w", err)
	}

	fmt.Fprintf(io.Out, "Failover complete\n")

	return nil
}

func handleFlexFailoverFail(ctx context.Context, app *flaps.App, machines []*fly.Machine) (err error) {
	io := iostreams.FromContext(ctx)
	flapsClient := flapsutil.ClientFromContext(ctx)

	leader, err := pickLeader(ctx, machines)
	if err != nil {
		return err
	}

	fmt.Fprintln(io.ErrOut, "Error promoting new leader, restarting existing leader")
	fmt.Println("Waiting for old leader to finish stopping")
	if err := retry.Do(
		func() error {
			leader, err = flapsClient.Get(ctx, app.Name, leader.ID)
			if err != nil {
				return err
			}

			// Because of the fact that we have to handle a failover fail at any time,
			//  it's possible that the leader hasn't even been stopped yet before failure
			// (due to pickNewLeader failing). If that happens, there's no reason to try and
			// stop that machine again, just to start it.
			switch leader.State {
			case "stopped", "started":
				return nil
			case "stopping":
				return fmt.Errorf("Old leader hasn't finished stopping")
			default:
				return fmt.Errorf("Old leader is in an unexpected state: %s", leader.State)
			}
		},
		retry.Context(ctx), retry.Attempts(60), retry.Delay(time.Second), retry.DelayType(retry.FixedDelay),
	); err != nil {
		return err
	}
	if leader.State == "started" {
		return nil
	}

	fmt.Println("Clearing existing machine lease...")

	// Clear the existing lease on this machine
	lease, err := flapsClient.FindLease(ctx, app.Name, leader.ID)
	if err != nil {
		if !strings.Contains(err.Error(), " lease not found") {
			return err
		}
	} else if lease.Data != nil {
		if err := flapsClient.ReleaseLease(ctx, app.Name, leader.ID, lease.Data.Nonce); err != nil {
			return err
		}
	}

	fmt.Println("Trying to start old leader")
	// Start the machine again
	leader, err = flapsClient.Get(ctx, app.Name, leader.ID)
	if err != nil {
		return err
	}

	mach, err := startFlexMachine(ctx, app.Name, leader.ID, leader.LeaseNonce)
	if err != nil {
		return err
	}
	if mach != nil && mach.Status == "error" {
		return fmt.Errorf("old leader %s could not be started: %s", leader.ID, mach.Message)
	}

	fmt.Println("Old leader started successfully")

	return nil
}

func startFlexMachine(ctx context.Context, appName, machineID, leaseNonce string) (*fly.MachineStartResponse, error) {
	flapsClient := flapsutil.ClientFromContext(ctx)
	var response *fly.MachineStartResponse

	err := retry.Do(
		func() error {
			var err error
			response, err = flapsClient.Start(ctx, appName, machineID, leaseNonce)
			if err == nil {
				return nil
			}

			var flapsErr *flaps.FlapsError
			if !errors.As(err, &flapsErr) {
				return retry.Unrecoverable(err)
			}

			message := err.Error()
			if flapsErr.ResponseStatusCode == http.StatusConflict &&
				strings.TrimPrefix(message, "aborted: ") == "machine still attempting to start" {
				if err := flapsClient.Wait(ctx, appName, machineID,
					flaps.WithWaitStates("started"), flaps.WithWaitTimeout(30*time.Second)); err != nil {
					return retry.Unrecoverable(err)
				}
				response = &fly.MachineStartResponse{}

				return nil
			}
			message = strings.TrimPrefix(message, "failed_precondition: ")
			if flapsErr.ResponseStatusCode != http.StatusPreconditionFailed ||
				(message != "machine still stopping, refusing to start" &&
					message != "machine still active, refusing to start" &&
					message != "unable to start machine from current state: 'stopping'") {
				return retry.Unrecoverable(err)
			}

			machine, getErr := flapsClient.Get(ctx, appName, machineID)
			if getErr == nil && machine.State == "started" {
				response = &fly.MachineStartResponse{}
				return nil
			}

			return err
		},
		retry.Context(ctx), retry.Attempts(31), retry.Delay(time.Second), retry.DelayType(retry.FixedDelay), retry.LastErrorOnly(true),
	)

	return response, err
}

func pickNewLeader(ctx context.Context, app *flaps.App, org *uiex.Organization, primaryCandidates []*fly.Machine, secondaryCandidates []*fly.Machine, allowSecondaryRegion bool) (*fly.Machine, error) {
	machineReasons := make(map[string]string)

	// We should go for the primary canddiates first, but the secondary candidates are also valid
	var candidates []*fly.Machine
	if allowSecondaryRegion {
		candidates = append(primaryCandidates, secondaryCandidates...)
	} else {
		candidates = primaryCandidates
	}

	for _, machine := range candidates {
		isValid := true
		if isLeader(machine) {
			isValid = false
			machineReasons[machine.ID] = "already leader"
		} else if !machine.AllHealthChecks().AllPassing() {
			isValid = false
			machineReasons[machine.ID] = "1+ health checks are not passing"
		} else if !passesDryRun(ctx, app, org, machine) {
			isValid = false
			machineReasons[machine.ID] = fmt.Sprintf("Running a dry run of `repmgr standby switchover` failed. Try running `fly ssh console -u postgres -C 'repmgr standby switchover -f /data/repmgr.conf --dry-run' -s -a %s` for more information. This was most likely due to the requirements for quorum not being met.", app.Name)
		}

		if isValid {
			return machine, nil
		}
	}

	err := "no leader could be chosen. Here are the reasons why: \n"
	for machineID, reason := range machineReasons {
		err = fmt.Sprintf("%s%s: %s\n", err, machineID, reason)
	}

	if len(candidates) == 0 && len(secondaryCandidates) > 0 && !allowSecondaryRegion {
		err += "No primary candidates were found, but secondary candidates were found. If you would like to failover to a secondary region, please run this command with the `--allow-secondary-region` flag\n"
	}

	err += "\nplease fix one or more of the above issues, and try again\n"

	return nil, errors.New(err)
}

// Before doing anything that might mess up, it's useful to check if a dry run of the failover command will work, since that allows repmgr to do some checks
func passesDryRun(ctx context.Context, app *flaps.App, org *uiex.Organization, machine *fly.Machine) bool {
	err := ssh.SSHConnect(&ssh.SSHParams{
		Ctx:      ctx,
		Org:      org,
		App:      app.Name,
		Username: "postgres",
		Dialer:   agent.DialerFromContext(ctx),
		Cmd:      "repmgr standby switchover -f /data/repmgr.conf --dry-run",
		Stdout:   nil,
		Stderr:   nil,
		Stdin:    nil,
	}, machine.PrivateIP)

	return err == nil
}
