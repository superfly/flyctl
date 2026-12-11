package ssh

import (
	"context"
	"fmt"
	"regexp"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/flag"
)

// The selectable inventory is already scoped to the app, region and process group.
// Show at most one example, and leave starting the Machine to the caller.
func machineRecoveryHint(ctx context.Context, app string, m *fly.Machine) string {
	target := fmt.Sprintf("%s -a %s", m.ID, app)
	status := fmt.Sprintf("Inspect its events with `fly machine status %s` and logs with `fly logs -a %s --machine %s --no-tail`.", target, app, m.ID)
	if m.HostStatus == fly.HostStatusUnknown || m.HostStatus == fly.HostStatusUnreachable {
		return fmt.Sprintf("the current state of machine %s in app %s could not be confirmed. %s", m.ID, app, status)
	}
	prefix := fmt.Sprintf("machine %s in app %s is %s. ", m.ID, app, m.State)
	if m.State == fly.MachineStateStopped && lastExitFailed(m) {
		return prefix + "Its last exit was unexpected. " + status
	}
	switch m.State {
	case fly.MachineStateStopped, fly.MachineStateSuspended:
		prefix += fmt.Sprintf("Start it with `fly machine start %s`.\n", target)
	case "starting":
		// A start is already in progress.
	default:
		return prefix + status
	}

	return prefix + fmt.Sprintf("Wait with `fly machine wait %s --state started`. ", target) + retryHint(ctx, app, m)
}

// Events are newest first. Only diagnose an exit from the current run.
func lastExitFailed(m *fly.Machine) bool {
	for _, event := range m.Events {
		if event == nil {
			continue
		}
		switch event.Type {
		case "start", "launch", "stop", "suspend":
			return false
		case "exit":
			if event.Request == nil {
				return false
			}
			exit := event.Request.ExitEvent
			if monitor := event.Request.MonitorEvent; monitor != nil && monitor.ExitEvent != nil {
				exit = monitor.ExitEvent
			}

			// A clean exit can report -1 for both signals.
			return exit != nil && !exit.RequestedStop && (exit.ExitCode != 0 || exit.GuestExitCode != 0 ||
				exit.OOMKilled || exit.Signal > 0 || exit.GuestSignal > 0)
		}
	}

	return false
}

var plainSelector = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

func retryHint(ctx context.Context, app string, m *fly.Machine) string {
	// Only reconstruct a plain console command. Keep SFTP, custom addresses
	// and remote commands on the original invocation without echoing them.
	original := fmt.Sprintf("Retry your original command with --machine %s.", m.ID)
	if flag.GetBool(ctx, "select") {
		// Pinning the Machine also turns off the container picker.
		cfg := m.GetConfig()
		if cfg != nil && len(cfg.Containers) > 1 && flag.GetString(ctx, "container") == "" && !flag.GetBool(ctx, "no-container") {
			return fmt.Sprintf("In your original command, replace -s/--select with --machine %s and choose a container with --container <name>.", m.ID)
		}
		original = fmt.Sprintf("To retry, replace -s/--select with --machine %s in your original command.", m.ID)
	}
	other := flag.GetFlagsName(ctx, []string{"app", "machine", "region", "process-group", "select"})
	if flag.FromContext(ctx).Lookup("command") == nil || len(flag.Args(ctx)) > 0 || len(other) > 0 {
		return original
	}

	retry := fmt.Sprintf("fly ssh console -a %s --machine %s", app, m.ID)
	for _, name := range []string{"region", "process-group"} {
		value := flag.GetString(ctx, name)
		if value == "" {
			continue
		}
		if !plainSelector.MatchString(value) {
			return original
		}
		retry += " --" + name + " " + value
	}

	return "Retry with `" + retry + "`."
}
