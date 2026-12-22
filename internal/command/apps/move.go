package apps

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/appsecrets"
	"github.com/superfly/flyctl/internal/command/deploy/statics"
	"github.com/superfly/flyctl/internal/flag/completion"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/logger"
	mach "github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/iostreams"
)

func newMove() *cobra.Command {
	const (
		long = `Move an app to another organization you belong to. Name the target with
--org or FLY_ORG, or pick it from a list in a terminal; without a terminal,
one of them is required.

Moving updates and restarts every Machine in the app, so expect downtime,
and the app may not come back healthy if it relies on services in its
current organization. You're asked to confirm first; pass --yes to skip
that, and without a terminal --yes is required. For managed Tigris statics, flyctl
copies the files used by Machines. The original bucket stays in the source
organization. Old and partial uploads may remain public and incur storage
charges. Check that every Machine came back with ` + "`fly status`" + `.`
		short = "Move an app to another organization"
		usage = "move <app name>"
	)

	move := command.New(usage, short, long, RunMove,
		command.RequireSession,
	)

	move.Args = cobra.ExactArgs(1)

	flag.Add(move,
		flag.Yes(),
		flag.Org(),
		flag.Bool{
			Name:        "skip-health-checks",
			Description: "Update machines without waiting for health checks",
			Default:     false,
		},
	)

	move.ValidArgsFunction = completion.Adapt(completion.CompleteApps)

	return move
}

// TODO: make internal once the move package is removed
func RunMove(ctx context.Context) error {
	var (
		appName     = flag.FirstArg(ctx)
		flapsClient = flapsutil.ClientFromContext(ctx)
		io          = iostreams.FromContext(ctx)
		colorize    = io.ColorScheme()
		logger      = logger.FromContext(ctx)
	)

	app, err := flapsClient.GetApp(ctx, appName)
	if err != nil {
		return fmt.Errorf("failed fetching app: %w", err)
	}

	logger.Infof("app %q is currently in organization %q", app.Name, app.Organization.Slug)
	org, err := prompt.Org(ctx)
	if err != nil {
		return err
	}

	// Flaps reports the raw org slug, while the org picked by the user may
	// carry the "personal" alias.
	if app.Organization.Slug == org.RawSlug || app.Organization.Slug == org.Slug {
		fmt.Fprintln(io.Out, "No changes to apply")

		return nil
	}

	if !flag.GetYes(ctx) {
		const msg = `Moving an app between organizations requires a complete shutdown and restart. This will result in some app downtime.
If the app relies on other services within the current organization, it may not come back up in a healthy manner.
Please confirm whether you wish to restart this app now.`
		fmt.Fprintln(io.ErrOut, colorize.Red(msg))

		switch confirmed, err := prompt.Confirmf(ctx, "Move app %s?", appName); {
		case err == nil:
			if !confirmed {
				return nil
			}
		case prompt.IsNonInteractive(err):
			return prompt.NonInteractiveError("--yes flag must be specified when not running interactively")
		default:
			return err
		}
	}

	ctx, err = BuildContextForApp(ctx, app)
	if err != nil {
		return err
	}

	return runMoveAppOnMachines(ctx, app, org)
}

func runMoveAppOnMachines(ctx context.Context, app *flaps.App, targetOrg *uiex.Organization) error {
	var (
		client           = flyutil.ClientFromContext(ctx)
		io               = iostreams.FromContext(ctx)
		skipHealthChecks = flag.GetBool(ctx, "skip-health-checks")
	)

	// A missing minimum is valid. If we can't read it, stop while the
	// user can still fix the local config and retry the move.
	minvers, err := appsecrets.GetMinvers(app.Name)
	if err != nil {
		return fmt.Errorf("failed to read the app's secrets version: %w", err)
	}

	listed, missing, err := mach.ListActiveWithMissingConfigs(ctx, app.Name)
	if err != nil {
		return err
	}
	machines, leases, err := mach.AcquireRenewableLeases(ctx, app.Name, listed)
	defer func() {
		// Keep the move's five-second cleanup budget after cancellation.
		cleanup := ctx
		if ctx.Err() != nil {
			var cancel context.CancelFunc
			cleanup, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
		}
		_ = leases.ReleaseLeases(cleanup)
	}()
	if err != nil {
		return err
	}

	oldOrg, err := uiexutil.AppOrganization(ctx, app)
	if err != nil {
		return fmt.Errorf("failed to find app's original organization: %w", err)
	}

	oldStaticsBucket, err := statics.FindBucket(ctx, app, oldOrg)
	if err != nil {
		return fmt.Errorf("failed to find app's original statics bucket: %w", err)
	}

	// Acquiring a lease can replace the listed config with a fresh one
	// from an unreachable host. Stop while the move is still retryable.
	for _, machine := range machines {
		if machine.Config == nil {
			return fmt.Errorf("missing config for Machine %s", machine.ID)
		}
	}

	var move *statics.BucketMove
	if oldStaticsBucket != nil {
		if len(missing) > 0 {
			return fmt.Errorf("cannot check statics, missing config for Machine %s", strings.Join(missing, ", "))
		}
		move, err = statics.PlanMove(oldStaticsBucket, app.Name, machines)
		if err != nil {
			return err
		}
		fmt.Fprintf(io.ErrOut, "Leaving statics bucket %s in %s. Old and partial uploads may remain public and incur storage charges.\n", oldStaticsBucket.Name, oldOrg.Slug)
	}
	// Limit the move and copy to the statics token lifetime. The Machines
	// still need their leases during the updates, even if the copy times out.
	staticsCtx := ctx
	if move != nil {
		var cancel context.CancelFunc
		staticsCtx, cancel = context.WithTimeout(ctx, time.Hour)
		defer cancel()
		for _, m := range machines {
			if m.LeaseNonce == "" {
				return fmt.Errorf("no lease acquired for Machine %s", m.ID)
			}
		}
		leases.StartBackgroundLeaseRefresh(ctx, 120*time.Second, 30*time.Second)
	}

	if _, err := client.MoveApp(staticsCtx, app.Name, targetOrg.ID); err != nil {
		return fmt.Errorf("failed moving app: %w", err)
	}

	// The app has moved. A statics failure must not skip the Machine updates.
	var staticsErr error
	if move != nil {
		staticsErr = moveAppStatics(staticsCtx, move, oldOrg, app, targetOrg)
	}
	updateErr := updateMovedMachines(ctx, app.Name, machines, skipHealthChecks, minvers, move != nil)
	if err := errors.Join(staticsErr, updateErr); err != nil {
		if oldStaticsBucket != nil {
			err = fmt.Errorf("%w\nCheck your statics. Machines may still point to the old bucket.", err)
		}

		return movedButErr(app, targetOrg, err)
	}
	fmt.Fprintf(io.Out, "successfully moved %s to %s\n", app.Name, targetOrg.Name)

	return nil
}

func moveAppStatics(ctx context.Context, move *statics.BucketMove, oldOrg *uiex.Organization, app *flaps.App, targetOrg *uiex.Organization) error {
	if err := context.Cause(ctx); err != nil {
		return fmt.Errorf("skipped moving statics bucket: %w", err)
	}
	release, err := uiexutil.LatestRelease(ctx, uiexutil.ClientFromContext(ctx), app.Name)
	if err != nil {
		return fmt.Errorf("failed to find app's current release: %w", err)
	}
	releaseVersion := 0
	if release != nil {
		releaseVersion = release.Version
	}

	if err := context.Cause(ctx); err != nil {
		return fmt.Errorf("skipped moving statics bucket: %w", err)
	}
	err = move.Copy(ctx, oldOrg, app, targetOrg, releaseVersion)
	if err != nil {
		return fmt.Errorf("failed to move statics bucket: %w", err)
	}

	return nil
}

// A statics operation may have outlasted the lease. An expired nonce
// alone doesn't stop a stale config from replacing a newer one.
func updateAfterStatics(ctx context.Context, appName string, m *fly.Machine, input *fly.LaunchMachineInput) error {
	if m.LeaseNonce == "" {
		return errors.New("no lease acquired")
	}
	leased := mach.NewLeasableMachine(flapsutil.ClientFromContext(ctx), iostreams.FromContext(ctx), appName, m, false)
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	expires, err := leased.VerifyLease(checkCtx)
	cancel()
	if err != nil {
		return err
	}

	// Leave room for clock skew and don't replay an ambiguous update.
	deadline := time.Unix(expires, 0).Add(-5 * time.Second)

	return mach.UpdateWithLeaseDeadline(ctx, appName, m, input, deadline)
}

// The app has already moved, so try each Machine even after a failure.
func updateMovedMachines(ctx context.Context, appName string, machines []*fly.Machine, skipHealthChecks bool, minvers *uint64, recheckLeases bool) error {
	update := mach.Update
	if recheckLeases {
		update = updateAfterStatics
	}
	var (
		errs   []error
		failed int
	)
	for i, machine := range machines {
		// Stop on Ctrl-C rather than send updates that are bound to fail.
		if ctx.Err() != nil {
			skipped := len(machines) - i
			failed += skipped
			errs = append(errs, fmt.Errorf("stopped before updating %d Machines: %w", skipped, context.Cause(ctx)))

			break
		}
		input := &fly.LaunchMachineInput{
			Name:              machine.Name,
			Region:            machine.Region,
			Config:            machine.Config,
			SkipHealthChecks:  skipHealthChecks,
			MinSecretsVersion: minvers,
		}
		if err := update(ctx, appName, machine, input); err != nil {
			// Most mach.Update errors already say "machine <id>".
			if machine.ID == "" || !strings.Contains(err.Error(), "machine "+machine.ID) {
				err = fmt.Errorf("machine %s: %w", machine.ID, err)
			}
			errs = append(errs, err)
			failed++
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%d of %d Machine updates failed or could not be confirmed:\n%w", failed, len(machines), errors.Join(errs...))
	}

	return nil
}

// movedButErr reports a failure after the app has already moved, so that the
// user doesn't retry the move. The cause is flattened to text on purpose: a
// wrapped context.Canceled would make the CLI exit 127 without printing it, and
// a wrapped DeadlineExceeded would exit 126, so this state always exits 1.
func movedButErr(app *flaps.App, targetOrg *uiex.Organization, err error) error {
	return fmt.Errorf("moved %s to %s, but %s\nRunning 'fly apps move' again won't retry failed steps. Check your Machines with 'fly machine list -a %s --json'.",
		app.Name, targetOrg.Name, err, app.Name)
}
