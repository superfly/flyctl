package machine

import (
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
)

// Ensure the last exit is scoped to the stopped version and its freshness remains explicit.
func TestStoppedHealthEvidence(t *testing.T) {
	for _, name := range []string{"requested", "monitor", "stale", "later start", "missing timestamp", "missing", "version changed", "different machine", "unverified", "ambiguous"} {
		t.Run(name, func(t *testing.T) {
			start := &fly.MachineEvent{Type: "start", Timestamp: 10}
			target := &fly.Machine{ID: "machine", Version: "v1", Events: []*fly.MachineEvent{start}}
			req := &fly.MachineRequest{ExitEvent: &fly.MachineExitEvent{RequestedStop: true}}
			event := &fly.MachineEvent{Type: "exit", Timestamp: 20, ID: "private", Request: req}
			current := &fly.Machine{ID: target.ID, Version: target.Version, State: fly.MachineStateStopped, Events: []*fly.MachineEvent{event, start}}
			want := "newer_than_target_history"
			switch name {
			case "monitor":
				req.ExitEvent = nil
				req.MonitorEvent = &fly.MachineMonitorEvent{ExitEvent: &fly.MachineExitEvent{OOMKilled: true, GuestExitCode: 137}}
			case "stale":
				target.Events = []*fly.MachineEvent{event}
				want = "stale"
			case "later start":
				start.Timestamp = 30
				want = "inconclusive"
			case "missing timestamp":
				event.Timestamp = 0
				want = "inconclusive"
			case "missing":
				current.Events = nil
				want = "missing"
			case "version changed":
				current.Version = "v2"
				want = ""
			case "different machine":
				current.ID = "other"
				want = ""
			case "unverified":
				target.Events = nil
				want = "unverified"
			case "ambiguous":
				req.MonitorEvent = &fly.MachineMonitorEvent{ExitEvent: &fly.MachineExitEvent{OOMKilled: true}}
				want = "ambiguous"
			}
			attrs := map[string]any{}
			for _, a := range stoppedHealthAttributes(target, current) {
				attrs[string(a.Key)] = a.Value.AsInterface()
			}
			if want == "" {
				require.Empty(t, attrs)
				return
			}
			require.Equal(t, want, attrs["health.stopped.exit_evidence"])
			switch name {
			case "requested", "unverified":
				require.Equal(t, true, attrs["health.stopped.requested_stop"])
			case "monitor":
				require.Equal(t, true, attrs["health.stopped.oom_killed"])
				require.Equal(t, int64(137), attrs["health.stopped.guest_exit_code"])
			default:
				require.Len(t, attrs, 1)
			}
		})
	}
}
