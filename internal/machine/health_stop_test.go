package machine

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/mock"
)

const healthLogs = "Check the logs with `fly logs -a test-app --machine machine --no-tail`."

// Ensure the last exit is scoped to the stopped version and its freshness remains explicit.
func TestStoppedHealthEvidence(t *testing.T) {
	for _, name := range []string{
		"requested", "monitor", "stale", "later start", "missing timestamp", "missing",
		"version changed", "different machine", "conflicting instance", "stopping",
		"unverified", "ambiguous", "late exit record",
	} {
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
			case "conflicting instance":
				current.InstanceID = "v2"
			case "late exit record":
				req.ExitEvent.ExitedAt = time.UnixMilli(5)
			case "stopping":
				current.State = "stopping"
				want = ""
			case "unverified":
				target.Events = nil
				want = "unverified"
			case "ambiguous":
				req.MonitorEvent = &fly.MachineMonitorEvent{ExitEvent: &fly.MachineExitEvent{OOMKilled: true}}
				want = "ambiguous"
			}
			evidence := inspectStoppedHealth(target, current)
			suggestion := evidence.suggestion("test-app", target, current, 0)
			attrs := map[string]any{}
			for _, a := range evidence.attributes() {
				attrs[string(a.Key)] = a.Value.AsInterface()
			}
			if want == "" {
				require.Empty(t, attrs)
				require.Empty(t, suggestion)
				return
			}
			require.Equal(t, want, attrs["health.stopped.exit_evidence"])
			// The trace still describes the event relative to the target.
			// Conflicting evidence must only suppress the CLI explanation.
			if name == "conflicting instance" {
				require.Empty(t, suggestion)
				require.Nil(t, evidence.confirmedExit(target, current, 0))
			} else if want != "newer_than_target_history" || name == "late exit record" {
				require.Equal(t, healthLogs, suggestion)
			}
			switch name {
			case "requested", "unverified", "conflicting instance", "late exit record":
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

func TestWaitForHealthchecksToPass_StoppedExit(t *testing.T) {
	for _, tc := range []struct {
		name, request, detail string
		start                 int64
		expected              bool // kept out of Sentry
	}{
		{"restarting", `{"exit_event":{"exit_code":17,"restarting":true},"restart_count":3}`, "exit code 17", 10, true},
		{"monitor", `{"MonitorEvent":{"exit_event":{"oom_killed":true,"exit_code":137}}}`, "an OOM kill (out of memory), exit code 137", 10, false},
		{"requested", `{"exit_event":{"requested_stop":true}}`, "a requested stop", 10, false},
		{"signal", `{"exit_event":{"signal":9,"exit_code":-1}}`, "signal 9", 10, false},
		{"no code", `{"exit_event":{"restarting":true,"signal":-1,"guest_exit_code":17,"guest_signal":9}}`, "", 10, false},
		{"zero", `{"exit_event":{"exit_code":0}}`, "", 10, false},
		{"exit before observed start", `{"exit_event":{"exit_code":1,"exited_at":"1970-01-01T00:00:00.005Z"}}`, "", 10, false},
		{"newer start already seen", `{"exit_event":{"exit_code":1}}`, "", 30, false},
		{"last code before signals", `{"exit_event":{"exit_code":128}}`, "exit code 128", 10, true},
		{"signal as exit code", `{"exit_event":{"exit_code":134,"signal":-1}}`, "exit code 134", 10, false},
		{"requested with a code", `{"exit_event":{"requested_stop":true,"exit_code":1}}`, "a requested stop, exit code 1", 10, false},
		{"OOM with a code", `{"exit_event":{"oom_killed":true,"exit_code":1}}`, "an OOM kill (out of memory), exit code 1", 10, false},
		{"clean VM exit", `{"exit_event":{"exit_code":7,"guest_exit_code":0,"signal":-1,"guest_signal":-1}}`, "exit code 7", 10, true},
		{"unknown VM exit", `{"exit_event":{"exit_code":7,"guest_exit_code":-1,"signal":-1,"guest_signal":-1}}`, "exit code 7", 10, false},
		{"VM failure", `{"exit_event":{"exit_code":1,"guest_exit_code":1}}`, "exit code 1", 10, false},
		{"VM signal", `{"exit_event":{"exit_code":1,"guest_signal":9}}`, "exit code 1", 10, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := &fly.Machine{
				ID: "machine", Version: "v1",
				Events: []*fly.MachineEvent{{Type: "launch", Timestamp: 1}},
				Config: &fly.MachineConfig{Checks: map[string]fly.MachineCheck{"ready": {}}},
			}
			var request fly.MachineRequest
			require.NoError(t, json.Unmarshal([]byte(tc.request), &request))
			reads := 0
			lm := newTestLeasableMachine(&mock.FlapsClient{GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
				reads++
				m := &fly.Machine{ID: target.ID, Version: target.Version, Checks: []*fly.MachineCheckStatus{{Name: "ready", Status: fly.Passing}}}
				switch reads {
				case 1:
					m.State = "starting"
					m.Events = []*fly.MachineEvent{{Type: "start", Timestamp: tc.start}}
				case 2:
					m.State = fly.MachineStateStopped
					m.Events = []*fly.MachineEvent{{Type: "exit", Timestamp: 20, Request: &request}}
				default:
					t.Fatal("unexpected read after stopped Machine")
				}

				return m, nil
			}}, target)
			err := lm.WaitForHealthchecksToPass(t.Context(), time.Second)
			require.EqualError(t, err, `cannot verify health of machine machine at version "v1": got machine machine at version "v1" in state "stopped"`)
			want := healthLogs
			if tc.detail != "" {
				want = "The Machine reported " + tc.detail + ".\n" + want
			}
			require.Equal(t, want, flyerr.GetErrorSuggestion(err))
			require.Equal(t, tc.expected, flyerr.IsExpected(err))
		})
	}
}
