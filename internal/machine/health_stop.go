package machine

import (
	fly "github.com/superfly/fly-go"
	"go.opentelemetry.io/otel/attribute"
)

// A stopped health poll can carry exit evidence without another API read.
// Never borrow a previous exit across a newer start, a version change or a
// different Machine. Even a matching version can have multiple restarts.
func stoppedHealthAttributes(target, current *fly.Machine) []attribute.KeyValue {
	if target.ID == "" || current.ID != target.ID || current.State != fly.MachineStateStopped ||
		updateVersion(target) == "" || updateVersion(current) != updateVersion(target) {
		return nil
	}
	evidence := attribute.Key("health.stopped.exit_evidence")
	if len(current.Events) == 0 {
		return []attribute.KeyValue{evidence.String("missing")}
	}
	latest := current.Events[0]
	if latest == nil || latest.Type != "exit" || latest.Request == nil || latest.Timestamp <= 0 {
		return []attribute.KeyValue{evidence.String("inconclusive")}
	}
	for _, event := range current.Events[1:] {
		if event == nil || event.Timestamp <= 0 || event.Timestamp >= latest.Timestamp {
			return []attribute.KeyValue{evidence.String("inconclusive")}
		}
	}
	// The API may return an exit directly or in the monitor envelope.
	exit := latest.Request.ExitEvent
	if monitor := latest.Request.MonitorEvent; monitor != nil && monitor.ExitEvent != nil {
		if exit != nil {
			return []attribute.KeyValue{evidence.String("ambiguous")}
		}
		exit = monitor.ExitEvent
	}
	if exit == nil {
		return []attribute.KeyValue{evidence.String("missing")}
	}
	freshness := "unverified"
	for _, event := range target.Events {
		if event == nil || event.Timestamp <= 0 {
			return []attribute.KeyValue{evidence.String("inconclusive")}
		}
		if event.Timestamp >= latest.Timestamp || event.ID != "" && event.ID == latest.ID {
			return []attribute.KeyValue{evidence.String("stale")}
		}
		freshness = "newer_than_target_history"
	}

	return []attribute.KeyValue{
		evidence.String(freshness),
		attribute.Bool("health.stopped.requested_stop", exit.RequestedStop),
		attribute.Bool("health.stopped.oom_killed", exit.OOMKilled),
		attribute.Bool("health.stopped.restarting", exit.Restarting),
		attribute.Int("health.stopped.exit_code", exit.ExitCode),
		attribute.Int("health.stopped.guest_exit_code", exit.GuestExitCode),
		attribute.Int("health.stopped.signal", exit.Signal),
		attribute.Int("health.stopped.guest_signal", exit.GuestSignal),
	}
}
