package ssh

import (
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/iostreams"
)

func TestSSHTargetStateGuidance(t *testing.T) {
	target := fly.Machine{ID: "chosen", Region: "ord", Config: &fly.MachineConfig{Metadata: map[string]string{"fly_process_group": "jobs"}}}
	other := &fly.Machine{ID: "bystander", Region: "iad", State: "started"}
	exited := func(e fly.MachineExitEvent) *fly.MachineEvent {
		return &fly.MachineEvent{Type: "exit", Request: &fly.MachineRequest{ExitEvent: &e}}
	}
	exit := exited(fly.MachineExitEvent{ExitCode: 1, Restarting: true})
	stop := exited(fly.MachineExitEvent{ExitCode: 130, RequestedStop: true})
	restart := &fly.MachineEvent{Type: "restart", Status: "stopping"}
	monitor := &fly.MachineMonitorEvent{ExitEvent: &fly.MachineExitEvent{Restarting: true, Signal: -1, GuestSignal: -1}}
	crash := &fly.MachineEvent{Type: "crash", Request: &fly.MachineRequest{ExitEvent: &fly.MachineExitEvent{Restarting: true}}}
	const (
		start = "fly machine start chosen -a demo"
		wait  = "fly machine wait chosen -a demo --state started"
		retry = "fly ssh console -a demo --machine chosen --region ord --process-group jobs"
		logs  = "fly logs -a demo --machine chosen --no-tail"
	)
	for _, tc := range []struct {
		name, state  string
		events       []*fly.MachineEvent
		args         []string
		multi        bool
		want, absent []string
	}{
		{name: "stopped in selected scope", state: "stopped", want: []string{start, wait, retry}},
		{name: "explicit created", state: fly.MachineStateCreated, args: []string{"--machine", "chosen"}, want: []string{start, wait, retry}, absent: []string{logs}},
		{name: "explicit suspended", state: "suspended", args: []string{"--machine", "chosen"}, want: []string{start, wait, retry}},
		{name: "starting", state: "starting", want: []string{wait, retry}, absent: []string{start}},
		{name: "starting after failure", state: "starting", events: []*fly.MachineEvent{{Type: "start"}, exit}, want: []string{wait, retry}, absent: []string{start, logs, "unexpected"}},
		{name: "starting before new event arrives", state: "starting", events: []*fly.MachineEvent{exit}, want: []string{wait, retry}, absent: []string{start, logs}},
		{name: "picker with command", state: "stopped", args: []string{"-s", "-C", "private-command"}, want: []string{"replace -s/--select with --machine chosen"}, absent: []string{"private-command", retry}},
		{name: "crashing", state: "stopped", events: []*fly.MachineEvent{exit}, want: []string{logs, "fly machine status chosen -a demo"}, absent: []string{start, wait}},
		{name: "restart pending", state: "stopped", events: []*fly.MachineEvent{exited(fly.MachineExitEvent{Restarting: true}), exit}, want: []string{wait, retry}, absent: []string{start, logs, "unexpected"}},
		{name: "user restart", state: "stopped", events: []*fly.MachineEvent{stop, restart}, want: []string{wait, retry}, absent: []string{start, logs}},
		{name: "metadata during user restart", state: "stopped", events: []*fly.MachineEvent{stop, {Type: "metadata_update", Status: "stopping"}, restart}, want: []string{wait, retry}, absent: []string{start, logs}},
		{name: "stop after previous restart", state: "stopped", events: []*fly.MachineEvent{stop, {Type: "stop", Status: "stopping"}, restart}, want: []string{start}, absent: []string{logs}},
		{name: "clean monitor restart", state: "stopped", events: []*fly.MachineEvent{{Type: "exit", Request: &fly.MachineRequest{MonitorEvent: monitor}}}, want: []string{wait, retry}, absent: []string{start, logs}},
		{name: "explicit crash", state: "stopped", events: []*fly.MachineEvent{{Type: "crash"}, {Type: "start"}}, want: []string{logs, "fly machine status chosen -a demo"}, absent: []string{start, wait}},
		{name: "crash with restart pending", state: "stopped", events: []*fly.MachineEvent{crash}, want: []string{logs}, absent: []string{start, wait}},
		{name: "old crash before restart", state: "stopped", events: []*fly.MachineEvent{{Type: "restart"}, crash}, want: []string{start}, absent: []string{logs}},
		{name: "previous deployment", state: "stopped", events: []*fly.MachineEvent{{Type: "launch"}, exit}, want: []string{start}, absent: []string{logs}},
		{name: "clean exit", state: "stopped", events: []*fly.MachineEvent{exited(fly.MachineExitEvent{Signal: -1, GuestSignal: -1})}, want: []string{start, wait, retry}, absent: []string{logs}},
		{name: "host signal", state: "stopped", events: []*fly.MachineEvent{exited(fly.MachineExitEvent{Signal: 9})}, want: []string{logs}, absent: []string{start}},
		{name: "guest signal", state: "stopped", events: []*fly.MachineEvent{exited(fly.MachineExitEvent{GuestSignal: 9})}, want: []string{logs}, absent: []string{start}},
		{name: "requested stop", state: "stopped", events: []*fly.MachineEvent{exited(fly.MachineExitEvent{ExitCode: 143, Signal: 15, RequestedStop: true}), exit}, want: []string{start}, absent: []string{logs}},
		{name: "failed", state: "failed", want: []string{logs}, absent: []string{start, wait}},
		{name: "remote command", state: "stopped", args: []string{"-C", "private-command"}, want: []string{start, "original command with --machine chosen"}, absent: []string{"private-command", retry}},
		{name: "interactive picker", state: "stopped", args: []string{"--select"}, want: []string{start, wait, retry}, absent: []string{"--select", "select machine chosen"}},
		{name: "container picker", state: "stopped", multi: true, args: []string{"-s"}, want: []string{"--machine chosen", "--container"}, absent: []string{retry}},
		{name: "container picker with command", state: "stopped", multi: true, args: []string{"-s", "-C", "private-command"}, want: []string{"--machine chosen", "--container"}, absent: []string{"private-command", retry}},
		{name: "explicit container", state: "stopped", multi: true, args: []string{"-s", "--container", "app"}, want: []string{"--machine chosen"}, absent: []string{"--container", retry}},
		{name: "machine namespace", state: "stopped", multi: true, args: []string{"-s", "--no-container"}, want: []string{"--machine chosen"}, absent: []string{"--container", retry}},
		{name: "explicit mismatch", state: "stopped", args: []string{"--machine", "chosen", "--region", "iad"}, want: []string{"not selected region"}, absent: []string{start, wait}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newConsole()
			require.NoError(t, cmd.ParseFlags(append([]string{"--region", "ord", "--process-group", "jobs"}, tc.args...)))
			streams, _, _, _ := iostreams.Test()
			ctx := flag.NewContext(iostreams.NewContext(t.Context(), streams), cmd.Flags())
			m := target
			m.State, m.Events = tc.state, tc.events
			if tc.multi {
				m.Config = &fly.MachineConfig{Metadata: target.Config.Metadata, Containers: []*fly.ContainerConfig{{Name: "sidecar"}, {Name: "app"}}}
			}
			ctx = flapsutil.NewContextWithClient(ctx, workflowSelectionClient{machines: []*fly.Machine{other, &m}})
			_, _, err := lookupAddressAndContainer(ctx, nil, nil, &flaps.App{Name: "demo"}, true)
			require.Error(t, err)
			for _, want := range tc.want {
				require.ErrorContains(t, err, want)
			}
			for _, absent := range append(tc.absent, "bystander") {
				require.NotContains(t, err.Error(), absent)
			}
		})
	}
}

func TestSSHRecoveryExampleUsesOnlyMatchingInventory(t *testing.T) {
	cmd := newConsole()
	require.NoError(t, cmd.ParseFlags([]string{"--region", "ord", "--process-group", "jobs"}))
	streams, _, _, _ := iostreams.Test()
	ctx := flag.NewContext(iostreams.NewContext(t.Context(), streams), cmd.Flags())
	jobs := &fly.MachineConfig{Metadata: map[string]string{"fly_process_group": "jobs"}}
	machines := []*fly.Machine{
		{ID: "unrelated", State: "started", Region: "ord", Config: &fly.MachineConfig{}},
		{ID: "one", State: "stopped", Region: "ord", Config: jobs},
		{ID: "two", State: "suspended", Region: "ord", Config: jobs},
	}
	ctx = flapsutil.NewContextWithClient(ctx, workflowSelectionClient{machines: machines})
	app := &flaps.App{Name: "demo"}
	_, err := selectMachine(ctx, app)
	require.ErrorContains(t, err, "fly machine list -a demo")
	require.ErrorContains(t, err, "For example, machine one")
	require.ErrorContains(t, err, "fly ssh console -a demo --machine one --region ord --process-group jobs")
	require.NotContains(t, err.Error(), "unrelated")
	require.NotContains(t, err.Error(), "two")

	machines[1].HostStatus = fly.HostStatusUnreachable
	_, err = selectMachine(ctx, app)
	require.ErrorContains(t, err, "could not be confirmed")
	require.NotContains(t, err.Error(), "fly machine start")
}
