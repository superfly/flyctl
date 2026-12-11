package machine

import (
	fly "github.com/superfly/fly-go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// recordSmokeRefusal describes the same first exit event used by the guard.
// An API response version match does not establish the exit event's version:
// MachineEvent carries no version, so that relation remains explicitly unknown.
func recordSmokeRefusal(span trace.Span, observed, expected *fly.Machine) {
	var exit, launch *fly.MachineEvent
	for _, event := range observed.Events {
		if event.Type == "exit" && exit == nil {
			exit = event
		}
		if event.Type == "launch" && launch == nil {
			launch = event
		}
	}
	if exit == nil || exit.Request == nil || exit.Request.ExitEvent == nil {
		span.SetAttributes(attribute.Bool("smoke.exit.available", false))
		return
	}
	launchRelation := "unknown"
	if launch != nil && exit.Timestamp > 0 && launch.Timestamp > 0 {
		switch {
		case exit.Timestamp < launch.Timestamp:
			launchRelation = "before"
		case exit.Timestamp == launch.Timestamp:
			launchRelation = "same_time"
		default:
			launchRelation = "after"
		}
	}
	version := func(machine *fly.Machine) string {
		if machine == nil {
			return ""
		}
		if machine.InstanceID != "" {
			return machine.InstanceID
		}

		return machine.Version
	}
	versionRelation := "unknown"
	if current, wanted := version(observed), version(expected); current != "" && wanted != "" {
		versionRelation = "different"
		if current == wanted {
			versionRelation = "matching"
		}
	}
	event := exit.Request.ExitEvent
	span.SetAttributes(
		attribute.String("smoke.refusal.reason", "repeated_unrequested_nonzero_exit"),
		attribute.Bool("smoke.exit.available", true),
		attribute.Int("smoke.exit.code", event.ExitCode),
		attribute.Int("smoke.exit.guest_code", event.GuestExitCode),
		attribute.Int("smoke.exit.signal", event.Signal),
		attribute.Int("smoke.exit.guest_signal", event.GuestSignal),
		attribute.Bool("smoke.exit.guest_details_indicated", event.GuestExitCode != 0 || event.GuestSignal != 0),
		attribute.Bool("smoke.exit.oom_indicated", event.OOMKilled),
		attribute.Bool("smoke.exit.requested_stop", event.RequestedStop),
		attribute.Bool("smoke.exit.restarting", event.Restarting),
		attribute.Int("smoke.exit.restart_count", exit.Request.RestartCount),
		attribute.String("smoke.exit.launch_relation", launchRelation),
		attribute.String("smoke.exit.version_relation", "unknown"),
		attribute.String("smoke.machine.version_relation", versionRelation),
	)
}
