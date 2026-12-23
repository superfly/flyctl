package machine

import (
	"fmt"
	"strings"

	fly "github.com/superfly/fly-go"
	"go.opentelemetry.io/otel/attribute"
)

type stoppedHealthEvidence struct {
	kind string
	exit *fly.MachineExitEvent
}

const freshHealthExit = "newer_than_target_history"

// A stopped health poll can carry exit evidence without another API read.
// Never borrow a previous exit across a newer start, a version change or a
// different Machine. Even a matching version can have multiple restarts.
func inspectStoppedHealth(target, current *fly.Machine) stoppedHealthEvidence {
	version := updateVersion(target)
	if target.ID == "" || current.ID != target.ID || current.State != fly.MachineStateStopped ||
		version == "" || updateVersion(current) != version {
		return stoppedHealthEvidence{}
	}
	if len(current.Events) == 0 {
		return stoppedHealthEvidence{kind: "missing"}
	}
	latest := current.Events[0]
	if latest == nil || latest.Type != "exit" || latest.Request == nil || latest.Timestamp <= 0 {
		return stoppedHealthEvidence{kind: "inconclusive"}
	}
	for _, event := range current.Events[1:] {
		if event == nil || event.Timestamp <= 0 || event.Timestamp >= latest.Timestamp {
			return stoppedHealthEvidence{kind: "inconclusive"}
		}
	}
	// The API may return an exit directly or in the monitor envelope.
	exit := latest.Request.ExitEvent
	if monitor := latest.Request.MonitorEvent; monitor != nil && monitor.ExitEvent != nil {
		if exit != nil {
			return stoppedHealthEvidence{kind: "ambiguous"}
		}
		exit = monitor.ExitEvent
	}
	if exit == nil {
		return stoppedHealthEvidence{kind: "missing"}
	}
	freshness := "unverified"
	for _, event := range target.Events {
		if event == nil || event.Timestamp <= 0 {
			return stoppedHealthEvidence{kind: "inconclusive"}
		}
		if event.Timestamp >= latest.Timestamp || event.ID != "" && event.ID == latest.ID {
			return stoppedHealthEvidence{kind: "stale"}
		}
		freshness = freshHealthExit
	}

	return stoppedHealthEvidence{kind: freshness, exit: exit}
}

func (e stoppedHealthEvidence) attributes() []attribute.KeyValue {
	if e.kind == "" {
		return nil
	}
	evidence := attribute.String("health.stopped.exit_evidence", e.kind)
	exit := e.exit
	if exit == nil {
		return []attribute.KeyValue{evidence}
	}

	return []attribute.KeyValue{
		evidence,
		attribute.Bool("health.stopped.requested_stop", exit.RequestedStop),
		attribute.Bool("health.stopped.oom_killed", exit.OOMKilled),
		attribute.Bool("health.stopped.restarting", exit.Restarting),
		attribute.Int("health.stopped.exit_code", exit.ExitCode),
		attribute.Int("health.stopped.guest_exit_code", exit.GuestExitCode),
		attribute.Int("health.stopped.signal", exit.Signal),
		attribute.Int("health.stopped.guest_signal", exit.GuestSignal),
	}
}

func (e stoppedHealthEvidence) suggestion(app string, target, current *fly.Machine, observedThrough int64) string {
	version := updateVersion(target)
	if e.kind == "" || app == "" || target.InstanceID != "" && target.InstanceID != version ||
		current.InstanceID != "" && current.InstanceID != version {
		return ""
	}
	logs := fmt.Sprintf("Check the logs with `fly logs -a %s --machine %s --no-tail`.", app, target.ID)
	if e.kind != freshHealthExit {
		return logs
	}

	// Traces compare the event to the target history. Before showing it
	// to the user, also check earlier polls and the time of the exit itself.
	latest := current.Events[0]
	if latest.Status != "" && latest.Status != fly.MachineStateStopped {
		return logs
	}
	for _, event := range current.Events[1:] {
		if event.ID != "" && event.ID == latest.ID {
			return logs
		}
		observedThrough = max(observedThrough, event.Timestamp)
	}
	for _, event := range target.Events {
		observedThrough = max(observedThrough, event.Timestamp)
	}
	if at := e.exit.ExitedAt.UnixMilli(); latest.Timestamp <= observedThrough || at > 0 && at <= observedThrough {
		return logs
	}

	var details []string
	if e.exit.RequestedStop {
		details = append(details, "a requested stop")
	}
	if e.exit.OOMKilled {
		details = append(details, "an OOM kill (out of memory)")
	}
	// Omitted numbers decode as zero and unavailable values can be -1.
	// GuestExitCode and GuestSignal describe the VM, not the app process.
	if e.exit.ExitCode > 0 {
		details = append(details, fmt.Sprintf("exit code %d", e.exit.ExitCode))
	}
	if e.exit.Signal > 0 {
		details = append(details, fmt.Sprintf("signal %d", e.exit.Signal))
	}
	if len(details) == 0 {
		return logs
	}

	return "The Machine reported " + strings.Join(details, ", ") + ".\n" + logs
}
