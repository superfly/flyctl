package machine

import (
	"context"
	"fmt"

	"github.com/pkg/errors"
	"github.com/spf13/cobra"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/iostreams"

	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/appsecrets"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	mach "github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/tracing"
)

func newUpdate() *cobra.Command {
	const (
		short = "Update a machine"
		long  = `Change the configuration of a Fly Machine: its image, command, size,
environment, services, files and so on. Settings you don't pass are kept,
including the image unless you give ` + "`--image`" + `, ` + "`--dockerfile`" + ` or a
` + "`--machine-config`" + ` that sets one. With no machine ID, you pick a machine of
the app from a list in a terminal; without a terminal, the ID is required.

fly shows a diff of the config changes and asks you to confirm; if nothing
would change, it exits with an error. ` + "`--yes`" + ` applies the update without the
diff, the prompt or that check, and is required without a terminal. After
the update, fly waits for the machine to settle and, if it started, for its
health checks to pass (skip this with ` + "`--skip-health-checks`" + `).
` + "`--skip-start`" + ` applies the update without starting the machine.

To read, set or remove metadata keys without a full update, use
` + "`fly machine metadata`" + `.`

		usage = "update [machine_id]"
	)

	cmd := command.New(usage, short, long, runUpdate,
		command.RequireSession,
		command.LoadAppNameIfPresent,
	)

	flag.Add(
		cmd,
		flag.Image(),
		sharedFlags,
		flag.Yes(),
		selectFlag,
		flag.Bool{
			Name:        "skip-start",
			Description: "Updates machine without starting it.",
			Default:     false,
		},
		flag.Bool{
			Name:        "skip-health-checks",
			Description: "Updates machine without waiting for health checks.",
			Default:     false,
		},
		flag.String{
			Name:        "command",
			Shorthand:   "C",
			Description: "Command to run",
		},
		flag.String{
			Name:        "mount-point",
			Description: "New volume mount point",
		},
		flag.Int{
			Name:        "wait-timeout",
			Description: "Seconds to wait for the Machine to settle after updating. Health checks have a separate 300-second timeout; use --skip-health-checks to skip them.",
			Default:     300,
		},
		flag.String{
			Name:        "container",
			Description: "Container whose image to update; defaults to \"app\" or the first container in the config. File flags apply to the Machine's top-level config, not this container.",
			Hidden:      false,
		},
		flag.BuildkitAddr(),
		flag.BuildkitImage(),
		flag.Buildkit(),
	)

	cmd.Args = cobra.RangeArgs(0, 1)

	_ = cmd.Flags().MarkDeprecated("cachedrive-size", "use --cache-disk-size instead")
	_ = cmd.Flags().MarkDeprecated("standby-for", standbyForDeprecation)
	_ = cmd.Flags().MarkDeprecated("detach", "it is ignored by fly machine update; use --skip-health-checks to skip waiting for health checks")

	return cmd
}

type updateStatusDenied struct {
	appName   string
	machineID string
	submitted *mach.SubmittedUpdateError
}

func (e updateStatusDenied) Error() string {
	if e.submitted.VersionConfirmed {
		return fmt.Sprintf("Machine %s was updated to version %s, but access to its health checks was denied.", e.machineID, e.submitted.Version)
	}
	return fmt.Sprintf("Machine %s update was submitted, but fly couldn't confirm version %s because access was denied.", e.machineID, e.submitted.Version)
}

func (e updateStatusDenied) Unwrap() error { return e.submitted }

func (e updateStatusDenied) Description() string {
	return fmt.Sprintf("Check your credentials, then run 'fly machine status %s --app %s --json'.", e.machineID, e.appName)
}

func runUpdate(ctx context.Context) (err error) {
	var (
		io               = iostreams.FromContext(ctx)
		autoConfirm      = flag.GetBool(ctx, "yes")
		skipHealthChecks = flag.GetBool(ctx, "skip-health-checks")
		skipStart        = flag.GetBool(ctx, "skip-start")
		image            = flag.GetString(ctx, "image")
		dockerfile       = flag.GetString(ctx, flag.Dockerfile().Name)
	)

	machineID := flag.FirstArg(ctx)
	haveMachineID := len(flag.Args(ctx)) > 0
	machine, ctx, err := selectOneMachine(ctx, "", machineID, haveMachineID)
	if err != nil {
		return err
	}
	appName := appconfig.NameFromContext(ctx)

	if machine.HostStatus != fly.HostStatusOk {
		return tracing.WithWorkflowErrorCode(fmt.Errorf("the machine is on an unreachable host, try again later"), tracing.WorkflowErrorMachineHostUnreachable)
	}

	// Acquire lease
	var releaseLeaseFunc func()
	err = tracing.WorkflowPhaseWithCode(ctx, "acquire_lease", tracing.WorkflowErrorMachineLease, func(ctx context.Context) error {
		var err error
		machine, releaseLeaseFunc, err = mach.AcquireLease(ctx, appName, machine)
		return err
	})
	defer releaseLeaseFunc()
	if err != nil {
		return err
	}

	var imageOrPath string
	if image != "" {
		imageOrPath = image
	} else if dockerfile != "" {
		imageOrPath = "."
	}

	// Identify configuration changes
	machineConf, err := tracing.WorkflowStepWithCode(ctx, "prepare_image", tracing.WorkflowErrorMachineConfiguration, func(ctx context.Context) (*fly.MachineConfig, error) {
		return determineMachineConfig(ctx, &determineMachineConfigInput{
			initialMachineConf: *machine.Config,
			appName:            appName,
			imageOrPath:        imageOrPath,
			region:             machine.Region,
			updating:           true,
		})
	})
	if err != nil {
		return err
	}

	if mp := flag.GetString(ctx, "mount-point"); mp != "" {
		if len(machineConf.Mounts) != 1 {
			return tracing.WithWorkflowErrorCode(fmt.Errorf("Machine doesn't have a volume attached"), tracing.WorkflowErrorMachineVolumeMissing)
		}
		machineConf.Mounts[0].Path = mp
	}

	// Prompt user to confirm changes
	if !autoConfirm {
		confirmed, err := tracing.WorkflowStepWithCode(ctx, "confirm_update", tracing.WorkflowErrorPrompt, func(ctx context.Context) (bool, error) {
			confirmed, err := mach.ConfirmConfigChanges(ctx, machine, *machineConf, "")
			var noChanges *mach.ErrNoConfigChangesFound
			switch {
			case errors.As(err, &noChanges):
				return confirmed, tracing.MachineFailureSite(ctx, "machine.no_changes", err)
			case prompt.IsNonInteractive(err):
				return confirmed, tracing.MachineFailureSite(ctx, "machine.non_interactive", err)
			default:
				return confirmed, tracing.MachineFailureSite(ctx, "machine.confirm", err)
			}
		})
		if err != nil {
			return err
		}
		if !confirmed {
			fmt.Fprintf(io.Out, "No changes to apply\n")

			return nil
		}
	}

	minvers, err := tracing.WorkflowStepWithCode(ctx, "lookup_secrets", tracing.WorkflowErrorConfigurationRead, func(context.Context) (*uint64, error) { return appsecrets.GetMinvers(appName) })
	if err != nil {
		return err
	}

	// Perform update
	input := &fly.LaunchMachineInput{
		Name:              machine.Name,
		Region:            machine.Region,
		Config:            machineConf,
		SkipLaunch:        len(machineConf.Standbys) > 0 || skipStart,
		SkipHealthChecks:  skipHealthChecks,
		Timeout:           flag.GetInt(ctx, "wait-timeout"),
		MinSecretsVersion: minvers,
	}
	if err := mach.UpdateSingle(ctx, appName, machine, input); err != nil {
		var submitted *mach.SubmittedUpdateError
		if errors.As(err, &submitted) && flapsutil.IsAuthorizationError(err) {
			return updateStatusDenied{appName: appName, machineID: machine.ID, submitted: submitted}
		}
		var timeoutErr mach.WaitTimeoutErr
		if errors.As(err, &timeoutErr) {
			return flyerr.GenericErr{
				Err:      timeoutErr.Error(),
				Descript: timeoutErr.Description(),
				Suggest:  "Try increasing the --wait-timeout",
			}
		}

		return err
	}

	fmt.Fprintf(io.Out, "\nMonitor machine status here:\nhttps://fly.io/apps/%s/machines/%s\n", appName, machine.ID)

	return nil
}
