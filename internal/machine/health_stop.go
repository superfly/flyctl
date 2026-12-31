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

// hasOtherInstance reports whether either Machine names an instance other than
// the target version.
func hasOtherInstance(target, current *fly.Machine) bool {
	version := updateVersion(target)

	return target.InstanceID != "" && target.InstanceID != version ||
		current.InstanceID != "" && current.InstanceID != version
}

// confirmedExit returns the exit that stopped this version of the Machine, or
// nil if it may be older than something already seen. Traces compare the event
// to the target history. Before relying on it, also check earlier polls and the
// time of the exit itself.
func (e stoppedHealthEvidence) confirmedExit(target, current *fly.Machine, observedThrough int64) *fly.MachineExitEvent {
	if e.kind != freshHealthExit || hasOtherInstance(target, current) {
		return nil
	}
	latest := current.Events[0]
	if latest.Status != "" && latest.Status != fly.MachineStateStopped {
		return nil
	}
	for _, event := range current.Events[1:] {
		if event.ID != "" && event.ID == latest.ID {
			return nil
		}
		observedThrough = max(observedThrough, event.Timestamp)
	}
	for _, event := range target.Events {
		observedThrough = max(observedThrough, event.Timestamp)
	}
	if at := e.exit.ExitedAt.UnixMilli(); latest.Timestamp <= observedThrough || at > 0 && at <= observedThrough {
		return nil
	}

	return e.exit
}

// appFailed reports whether exit shows the app ending with an error of its own,
// rather than a requested stop, an OOM kill, a signal or a VM failure. A signal
// can arrive as 128 + signal with no separate signal field. A VM exit code
// of -1 can mean the wait for the VM failed even if the app reported a code.
func appFailed(exit *fly.MachineExitEvent) bool {
	return exit != nil && !exit.RequestedStop && !exit.OOMKilled &&
		exit.Signal <= 0 && exit.GuestSignal <= 0 && exit.GuestExitCode == 0 &&
		exit.ExitCode > 0 && exit.ExitCode <= 128
}

func (e stoppedHealthEvidence) suggestion(app string, target, current *fly.Machine, observedThrough int64) string {
	if e.kind == "" || app == "" || hasOtherInstance(target, current) {
		return ""
	}
	logs := fmt.Sprintf("Check the logs with `fly logs -a %s --machine %s --no-tail`.", app, target.ID)
	exit := e.confirmedExit(target, current, observedThrough)
	if exit == nil {
		return logs
	}

	var details []string
	if exit.RequestedStop {
		details = append(details, "a requested stop")
	}
	if exit.OOMKilled {
		details = append(details, "an OOM kill (out of memory)")
	}
	// Omitted numbers decode as zero and unavailable values can be -1.
	// GuestExitCode and GuestSignal describe the VM, not the app process.
	if exit.ExitCode > 0 {
		details = append(details, fmt.Sprintf("exit code %d", exit.ExitCode))
	}
	if exit.Signal > 0 {
		details = append(details, fmt.Sprintf("signal %d", exit.Signal))
	}
	if len(details) == 0 {
		return logs
	}

	return "The Machine reported " + strings.Join(details, ", ") + ".\n" + logs
}
