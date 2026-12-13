package machine

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/mock"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Ensure the real smoke wait describes only its actual crash refusal while preserving stops, recovery and unknown legacy event/version relations.
func TestSmokeRefusalDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name            string
		refuses         bool
		launch, version string
	}{
		{name: "oom refusal", refuses: true, launch: "after", version: "matching"},
		{name: "older exit", refuses: true, launch: "before", version: "matching"},
		{name: "different response version", refuses: true, launch: "after", version: "different"},
		{name: "legacy unknown", refuses: true, launch: "unknown", version: "unknown"},
		{name: "requested stop"},
		{name: "not restarting"},
		{name: "first restart"},
		{name: "zero exit"},
		{name: "no exit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			previous := otel.GetTracerProvider()
			otel.SetTracerProvider(provider)
			t.Cleanup(func() { otel.SetTracerProvider(previous); _ = provider.Shutdown(context.Background()) })
			const sensitive = "synthetic-private-version-and-event-id"
			now := time.Now()
			exit := &fly.MachineEvent{ID: sensitive, Type: "exit", Timestamp: now.Add(-time.Second).UnixMilli(), Request: &fly.MachineRequest{RestartCount: 3, ExitEvent: &fly.MachineExitEvent{ExitCode: 137, GuestSignal: 9, Signal: 9, Restarting: true, OOMKilled: true}}}
			launch := &fly.MachineEvent{ID: sensitive, Type: "launch", Timestamp: now.Add(-5 * time.Second).UnixMilli()}
			observed := &fly.Machine{ID: sensitive, InstanceID: sensitive, Events: []*fly.MachineEvent{exit, launch}}
			switch tc.name {
			case "older exit":
				exit.Timestamp = now.Add(-10 * time.Second).UnixMilli()
				observed.Events = []*fly.MachineEvent{{Type: "start", Timestamp: now.Add(-time.Second).UnixMilli()}, launch, exit}
			case "different response version":
				observed.InstanceID = sensitive + "-other"
			case "legacy unknown":
				observed.InstanceID = ""
				exit.Timestamp, launch.Timestamp = 0, 0
				exit.Request.ExitEvent = &fly.MachineExitEvent{ExitCode: 1, Restarting: true}
			case "requested stop":
				exit.Request.ExitEvent.RequestedStop = true
			case "not restarting":
				exit.Request.ExitEvent.Restarting = false
			case "first restart":
				exit.Request.RestartCount = 1
			case "zero exit":
				exit.Request.ExitEvent.ExitCode = 0
			case "no exit":
				observed.Events = []*fly.MachineEvent{launch}
			}
			calls := 0
			client := &mock.FlapsClient{GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
				calls++
				if calls == 1 {
					return observed, nil
				}
				return &fly.Machine{Events: []*fly.MachineEvent{{Type: "start", Timestamp: now.Add(-20 * time.Second).UnixMilli()}, {Type: "launch", Timestamp: now.Add(-30 * time.Second).UnixMilli()}}}, nil
			}}
			lm := newTestLeasableMachine(client, &fly.Machine{ID: sensitive, InstanceID: sensitive})
			err := lm.WaitForSmokeChecksToPass(t.Context())
			if tc.refuses {
				require.EqualError(t, err, "the app appears to be crashing")
				require.Equal(t, 1, calls)
			} else {
				require.NoError(t, err)
				require.Equal(t, 2, calls)
			}
			attrs := map[string]any{}
			for _, span := range recorder.Ended() {
				if span.Name() == "wait_for_smoke_checks" {
					for _, attr := range span.Attributes() {
						if strings.HasPrefix(string(attr.Key), "smoke.") {
							attrs[string(attr.Key)] = attr.Value.AsInterface()
							require.NotContains(t, fmt.Sprint(attr.Value.AsInterface()), sensitive)
						}
					}
				}
			}
			if !tc.refuses {
				require.Empty(t, attrs)
				return
			}
			require.Equal(t, "repeated_unrequested_nonzero_exit", attrs["smoke.refusal.reason"])
			require.Equal(t, true, attrs["smoke.exit.available"])
			require.Equal(t, int64(exit.Request.ExitEvent.ExitCode), attrs["smoke.exit.code"])
			require.Equal(t, int64(exit.Request.RestartCount), attrs["smoke.exit.restart_count"])
			require.Equal(t, tc.name != "legacy unknown", attrs["smoke.exit.oom_indicated"])
			require.Equal(t, tc.name != "legacy unknown", attrs["smoke.exit.guest_details_indicated"])
			require.Equal(t, tc.launch, attrs["smoke.exit.launch_relation"])
			require.Equal(t, "unknown", attrs["smoke.exit.version_relation"])
			require.Equal(t, tc.version, attrs["smoke.machine.version_relation"])
		})
	}
}
