package deploy

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
)

func TestBlueGreenStopRetry(t *testing.T) {
	for _, tc := range []struct {
		name          string
		status, posts int
		observe       bool
	}{
		{"false miss", 404, 2, true},
		{"delete timeout", 404, 2, true},
		{"delete lost response", 404, 2, true},
		{"changed before cleanup", 404, 2, true},
		{"lost lease before cleanup", 404, 2, true},
		{"second miss", 404, 2, false},
		{"unleased", 404, 1, false},
		{"gone", 404, 1, false},
		{"replaced", 404, 1, false},
		{"restarted", 404, 1, false},
		{"different lease", 404, 1, false},
		{"lease missing", 404, 1, false},
		{"renewed on replacement", 404, 1, false},
		{"lease expiring", 404, 1, false},
		{"transient", 503, 2, false},
		{"suspended", 429, 2, false},
		{"transient then missing", 503, 2, false},
		{"ambiguous URL", 404, 1, false},
		{"already stopped", 404, 1, false},
		{"abort", 404, 1, false},
		{"no response", 0, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &mock.FlapsClient{}
			bg := newBlueGreenStrategy(c, 1)
			t.Cleanup(bg.ctrlcHook.Done)
			bg.aborted = make(chan struct{})
			lm := bg.blueMachines[0].leasableMachine
			m := lm.Machine()
			m.State, m.Version, m.InstanceID = "started", "v1", "v1"
			m.Events = []*fly.MachineEvent{{ID: "original", Type: "start", Status: "started"}}
			if tc.name == "suspended" {
				m.State = "suspended"
			}
			data := &fly.MachineLeaseData{Version: "v1", Nonce: "original", ExpiresAt: time.Now().Add(13 * time.Second).Unix()}
			grant := &fly.MachineLease{Status: "success", Data: data}
			c.AcquireLeaseFunc = func(context.Context, string, string, *int) (*fly.MachineLease, error) { return grant, nil }
			if tc.name != "unleased" {
				require.NoError(t, lm.AcquireLease(t.Context(), 13*time.Second))
			}
			posts, reads, leases := 0, 0, 0
			failure := &flaps.FlapsError{ResponseStatusCode: tc.status, OriginalError: errors.New("stop failed")}
			if tc.name == "ambiguous URL" {
				failure.OriginalError = errors.New("geofly not found")
			}
			c.StopFunc = func(ctx context.Context, _ string, in fly.StopMachineInput, nonce string) error {
				posts++
				if posts == 1 {
					return failure
				}
				if tc.name == "transient then missing" {
					return &flaps.FlapsError{ResponseStatusCode: 404, OriginalError: errors.New("missing")}
				}
				if tc.status != 404 {
					return nil
				}
				deadline, ok := ctx.Deadline()
				if in.ID != m.ID || nonce != "original" || !ok || deadline.After(time.Unix(data.ExpiresAt-1, 0)) || leases != 1 || reads != 1 {
					t.Error("stop replayed without verifying the original run and lease")
				}
				if tc.name == "second miss" {
					return failure
				}

				return nil
			}
			c.FindLeaseFunc = func(context.Context, string, string) (*fly.MachineLease, error) {
				leases++
				switch tc.name {
				case "lost lease before cleanup":
					if leases > 1 {
						data.Nonce = "different"
					}
				case "different lease":
					data.Nonce = "different"
				case "lease missing":
					return nil, errors.New("no lease")
				case "renewed on replacement":
					data.Version = "v2"
				case "lease expiring":
					data.ExpiresAt = time.Now().Unix() + 1
				}

				return grant, nil
			}
			c.GetFunc = func(ctx context.Context, _, _ string) (*fly.Machine, error) {
				reads++
				if posts == 2 {
					current, err := lostStopSnapshot(ctx, "stopped", m, 0, bg.aborted, func() {})
					if tc.name == "changed before cleanup" && reads == 3 {
						current.Version, current.InstanceID = "v2", "v2"
					}

					return current, err
				}
				current := *m
				switch tc.name {
				case "gone", "ambiguous URL":
					return nil, &flaps.FlapsError{ResponseStatusCode: 404}
				case "replaced":
					current.Version, current.InstanceID = "v2", "v2"
				case "restarted":
					current.Events = []*fly.MachineEvent{{ID: "new", Type: "start", Status: "started"}, m.Events[0]}
				case "already stopped":
					current.State = "stopped"
				case "abort":
					close(bg.aborted)
				}

				return &current, nil
			}
			deletes := 0
			c.DestroyFunc = func(ctx context.Context, _ string, in fly.RemoveMachineInput, nonce string) error {
				deletes++
				if _, ok := ctx.Deadline(); !ok || in.ID != m.ID || in.Kill || nonce != "original" || reads != 3 || leases != 2 {
					t.Error("cleanup lost its lease or force-deleted without a fresh check")
				}
				switch tc.name {
				case "delete timeout":
					return &flaps.FlapsError{ResponseStatusCode: 408, OriginalError: errors.New("timeout")}
				case "delete lost response":
					return errors.New("unexpected EOF")
				}

				return nil
			}
			err := bg.StopBlueMachines(t.Context())
			require.Equal(t, tc.posts, posts)
			switch tc.name {
			case "abort":
				require.ErrorIs(t, err, ErrAborted)
			case "false miss", "changed before cleanup", "lost lease before cleanup", "delete timeout", "delete lost response":
				require.NoError(t, err)
				require.ErrorIs(t, bg.blueMachines[0].blueLookupErr, failure)
			case "transient", "suspended":
				require.NoError(t, err)
				require.Empty(t, bg.stopErrors)
				require.Zero(t, reads+leases)
			case "transient then missing":
				require.NoError(t, err)
				require.True(t, isFlapsNotFound(bg.stopErrors[m.ID]))
				require.NotContains(t, bg.stopErrors[m.ID].Error(), "stop retry:")
				require.Zero(t, reads+leases)
			default:
				require.NoError(t, err)
				require.ErrorIs(t, bg.stopErrors[m.ID], failure)
			}
			if tc.name == "no response" || tc.name == "unleased" {
				require.Zero(t, reads+leases)
			}
			if tc.observe {
				require.NoError(t, bg.WaitForBlueMachinesToBeStopped(t.Context()))
				err := bg.DestroyBlueMachines(t.Context())
				switch tc.name {
				case "false miss":
					require.NoError(t, err)
					require.Equal(t, 1, deletes)
					require.Empty(t, bg.stopErrors)
				case "delete timeout", "delete lost response":
					require.Error(t, err)
					require.Equal(t, 1, deletes)
				default:
					require.Error(t, err)
					require.Zero(t, deletes)
				}
			}
		})
	}
}

// Each phase can reach a different API replica. Exercise the real teardown
// with a lease and a full event history, including changes between phases.
func TestBlueGreenLookupMiss(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		misses      map[string]int
	}{
		{"tag", "started", map[string]int{"tag": 1}},
		{"cordon", "started", map[string]int{"cordon": 1}},
		{"stop", "started", map[string]int{"stop": 1}},
		{"destroy", "started", map[string]int{"destroy": 1}},
		{"all", "started", map[string]int{"tag": 2, "cordon": 2, "stop": 1, "destroy": 2}},
		{"stopped tag", "stopped", map[string]int{"tag": 1}},
		{"stopped cordon", "stopped", map[string]int{"cordon": 1}},
		{"stopped destroy", "stopped", map[string]int{"destroy": 1}},
		{"kept stopped", "stopped", map[string]int{"tag": 1}},
		{"suspended tag", "suspended", map[string]int{"tag": 1}},
		{"suspended cordon", "suspended", map[string]int{"cordon": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &mock.FlapsClient{}
			bg, m := leasedBlueMachine(t, c)
			m.State = tc.state
			switch m.State {
			case "stopped":
				m.Events = []*fly.MachineEvent{
					{ID: "m2", Type: "metadata_update", Status: "stopped"},
					{ID: "m1", Type: "metadata_update", Status: "stopped"},
					{ID: "exit", Type: "exit", Status: "stopped"},
					{ID: "stop", Type: "stop", Status: "stopping"},
				}
				if tc.name == "kept stopped" {
					m.Events = []*fly.MachineEvent{
						{ID: "ready", Type: "uncordon", Status: "stopped"},
						{ID: "idle", Type: "update", Status: "stopped", Source: "flyd"},
					}
				}
			case "suspended":
				m.Events = []*fly.MachineEvent{{ID: "idle", Type: "suspension", Status: "suspended"}}
			}
			current := *m
			record := func(kind, state string) {
				current.State = state
				current.Events = append([]*fly.MachineEvent{{ID: kind, Type: kind, Status: state}}, current.Events...)
				current.Events = current.Events[:min(5, len(current.Events))]
			}
			calls := map[string]int{}
			missed := false
			call := func(ctx context.Context, operation string) error {
				calls[operation]++
				if missed {
					if _, ok := ctx.Deadline(); !ok {
						t.Errorf("unbounded %s after a miss", operation)
					}
				}
				if calls[operation] <= tc.misses[operation] {
					missed = true
					return missingBlueMachine()
				}
				switch operation {
				case "tag":
					record("metadata_update", current.State)
				case "cordon":
					record("cordon", current.State)
				case "stop":
					// Stopping an already stopped Machine adds no event.
					switch current.State {
					case "started":
						record("stop", "stopping")
						record("exit", "stopped")
					case "suspended":
						record("stop", "stopped")
					}
				}

				return nil
			}
			c.SetMetadataFunc = func(ctx context.Context, _, _, key, value string) error {
				if key != fly.MachineConfigMetadataKeyFlyctlBGTag || value != safeToDestroyValue {
					t.Error("wrong tag")
				}
				return call(ctx, "tag")
			}
			c.CordonFunc = func(ctx context.Context, _, _, nonce string) error {
				if nonce != "original" {
					t.Error("cordon lost the lease")
				}
				return call(ctx, "cordon")
			}
			c.StopFunc = func(ctx context.Context, _ string, _ fly.StopMachineInput, nonce string) error {
				if nonce != "original" {
					t.Error("stop lost the lease")
				}
				return call(ctx, "stop")
			}
			c.WaitFunc = func(context.Context, string, string, ...flaps.WaitOption) error { return nil }
			c.GetFunc = func(context.Context, string, string) (*fly.Machine, error) {
				snapshot := current

				return &snapshot, nil
			}
			c.DestroyFunc = func(ctx context.Context, _ string, in fly.RemoveMachineInput, nonce string) error {
				if nonce != "original" || (missed && in.Kill) {
					t.Error("unsafe delete")
				}
				return call(ctx, "destroy")
			}
			ctx := flapsutil.NewContextWithClient(t.Context(), c)
			require.NoError(t, bg.TagBlueMachinesAsSafeForDeletion(ctx))
			require.NoError(t, bg.tearDownBlueMachines(ctx, 0))
			for _, op := range []string{"tag", "cordon", "stop", "destroy"} {
				require.Equal(t, 1+tc.misses[op], calls[op], op)
			}
		})
	}
}

func TestBlueGreenMixedTagFailures(t *testing.T) {
	c := &mock.FlapsClient{}
	bg := newBlueGreenStrategy(c, 3)
	t.Cleanup(bg.ctrlcHook.Done)
	bg.appConfig.AppName = bg.app.Name
	var output blueGreenOutputBuffer
	bg.io.ErrOut = &output
	c.SetMetadataFunc = func(_ context.Context, _, id, _, _ string) error {
		switch id {
		case "1":
			return missingBlueMachine()
		case "2":
			return &flaps.FlapsError{ResponseStatusCode: 503, OriginalError: errors.New("unavailable")}
		}

		return nil
	}

	require.NoError(t, bg.TagBlueMachinesAsSafeForDeletion(t.Context()))
	got := output.String()
	require.Equal(t, 1, strings.Count(got, "fly machine status"))
	require.Contains(t, got, "fly machine status -a test-app 1\n")
	require.Contains(t, got, "1 blue machine(s) could not be tagged")
	require.Equal(t, 1, strings.Count(got, "fly machine destroy"))
	require.Contains(t, got, "fly machine destroy --force -a test-app 2\n")
}

func TestBlueGreenUnreachableTagMiss(t *testing.T) {
	for _, scenario := range []string{"still unreachable", "recovered", "replacement", "lost lease", "delete refused", "restart before outage"} {
		t.Run(scenario, func(t *testing.T) {
			c := &mock.FlapsClient{}
			bg, m := leasedBlueMachine(t, c)
			if scenario != "restart before outage" {
				m.HostStatus, m.Events = fly.HostStatusUnreachable, nil
			}
			tags, reads, deletes := 0, 0, 0
			c.SetMetadataFunc = func(context.Context, string, string, string, string) error {
				tags++
				return missingBlueMachine()
			}
			c.GetFunc = func(context.Context, string, string) (*fly.Machine, error) {
				reads++
				current := *m
				if scenario == "restart before outage" {
					if reads == 1 {
						current.Events = append([]*fly.MachineEvent{{ID: "again", Type: "start", Status: "started"}}, m.Events...)
					} else {
						current.HostStatus, current.Events = fly.HostStatusUnreachable, nil
					}
				} else if reads > 1 { // after the host refresh
					switch scenario {
					case "recovered":
						current.HostStatus = fly.HostStatusOk
					case "replacement":
						current.Version, current.InstanceID = "v2", "v2"
					}
				}

				return &current, nil
			}
			if scenario == "lost lease" {
				c.FindLeaseFunc = func(context.Context, string, string) (*fly.MachineLease, error) {
					return nil, missingBlueMachine()
				}
			}
			c.DestroyFunc = func(ctx context.Context, _ string, in fly.RemoveMachineInput, nonce string) error {
				deletes++
				if _, ok := ctx.Deadline(); !ok || in.ID != m.ID || nonce != "original" || !in.Kill {
					t.Error("unverified unreachable cleanup")
				}
				if scenario == "delete refused" {
					return &flaps.FlapsError{ResponseStatusCode: 409, OriginalError: errors.New("stale nonce")}
				}

				return nil
			}
			require.NoError(t, bg.TagBlueMachinesAsSafeForDeletion(t.Context()))
			err := bg.tearDownBlueMachines(t.Context(), 0)
			require.Equal(t, 1, tags)
			switch scenario {
			case "still unreachable":
				require.NoError(t, err)
				require.Equal(t, 1, deletes)
			case "delete refused":
				require.Error(t, err)
				require.Equal(t, 1, deletes)
			default:
				require.Error(t, err)
				require.Zero(t, deletes)
			}
		})
	}
}

func TestBlueGreenIdleRestartAfterMiss(t *testing.T) {
	for _, scenario := range []string{"restart requested", "restart reported later"} {
		t.Run(scenario, func(t *testing.T) {
			c := &mock.FlapsClient{}
			bg, m := leasedBlueMachine(t, c)
			m.State = "stopped"
			m.Events = []*fly.MachineEvent{
				{ID: "tag", Type: "metadata_update", Status: "stopped"},
				{ID: "exit", Type: "exit", Status: "stopped", Request: &fly.MachineRequest{ExitEvent: &fly.MachineExitEvent{RequestedStop: true}}},
				{ID: "end", Type: "stop", Status: "stopping"},
			}
			current := *m
			if scenario == "restart requested" {
				m.Events[2].Type = "restart"
			} else {
				exit := &fly.MachineEvent{ID: "exit", Type: "exit", Status: "stopped", Request: &fly.MachineRequest{ExitEvent: &fly.MachineExitEvent{Restarting: true}}}
				current.Events = []*fly.MachineEvent{m.Events[0], exit, m.Events[2]}
			}
			c.GetFunc = func(context.Context, string, string) (*fly.Machine, error) { return &current, nil }
			calls := 0
			c.CordonFunc = func(context.Context, string, string, string) error {
				calls++
				return missingBlueMachine()
			}
			require.NoError(t, bg.CordonBlueMachines(t.Context()))
			require.Equal(t, 1, calls)
			require.Error(t, bg.WaitForBlueMachinesToBeStopped(t.Context()))
		})
	}
}

func missingBlueMachine() error {
	return &flaps.FlapsError{ResponseStatusCode: 404, OriginalError: errors.New("machine not found")}
}

func leasedBlueMachine(t *testing.T, c *mock.FlapsClient) (*blueGreen, *fly.Machine) {
	t.Helper()
	bg := newBlueGreenStrategy(c, 1)
	t.Cleanup(bg.ctrlcHook.Done)
	bg.aborted = make(chan struct{})
	lm := bg.blueMachines[0].leasableMachine
	m := lm.Machine()
	m.State, m.Version, m.InstanceID = "started", "v1", "v1"
	m.Events = []*fly.MachineEvent{{ID: "original", Type: "start", Status: "started"}}
	grant := &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Version: "v1", Nonce: "original", ExpiresAt: time.Now().Add(time.Minute).Unix()}}
	c.AcquireLeaseFunc = func(context.Context, string, string, *int) (*fly.MachineLease, error) { return grant, nil }
	c.FindLeaseFunc = func(context.Context, string, string) (*fly.MachineLease, error) { return grant, nil }
	require.NoError(t, lm.AcquireLease(t.Context(), time.Minute))

	return bg, m
}

func TestBlueGreenChangedAfterMiss(t *testing.T) {
	for _, op := range []string{"tag", "cordon", "destroy"} {
		for _, scenario := range []string{"replacement", "restart", "lost lease", "failed lookup"} {
			t.Run(op+"/"+scenario, func(t *testing.T) {
				c := &mock.FlapsClient{}
				bg, m := leasedBlueMachine(t, c)
				var output blueGreenOutputBuffer
				bg.io.ErrOut = &output
				writes := 0
				miss := func() error { writes++; return missingBlueMachine() }
				c.SetMetadataFunc = func(context.Context, string, string, string, string) error { return miss() }
				c.CordonFunc = func(context.Context, string, string, string) error { return miss() }
				c.DestroyFunc = func(context.Context, string, fly.RemoveMachineInput, string) error { return miss() }
				c.StopFunc = func(context.Context, string, fly.StopMachineInput, string) error { return miss() }
				if scenario == "lost lease" {
					c.FindLeaseFunc = func(context.Context, string, string) (*fly.MachineLease, error) { return nil, missingBlueMachine() }
				}
				c.GetFunc = func(ctx context.Context, _, _ string) (*fly.Machine, error) {
					current := *m
					if op == "destroy" {
						stopped, _ := lostStopSnapshot(ctx, "stopped", m, 0, bg.aborted, func() {})
						current = *stopped
					}
					switch scenario {
					case "replacement":
						current.Version, current.InstanceID = "v2", "v2"
					case "restart":
						current.Events = append([]*fly.MachineEvent{{ID: "again", Type: "start", Status: "started"}}, current.Events...)
					case "failed lookup":
						return nil, context.DeadlineExceeded
					}

					return &current, nil
				}
				if op == "destroy" {
					require.Error(t, bg.DestroyBlueMachines(t.Context()))
				} else {
					if op == "tag" {
						require.NoError(t, bg.TagBlueMachinesAsSafeForDeletion(t.Context()))
					}
					require.NoError(t, bg.CordonBlueMachines(t.Context()))
					require.NoError(t, bg.StopBlueMachines(t.Context()))
					require.Error(t, bg.stopErrors[m.ID])
				}
				require.Equal(t, 1, writes)
				require.NotContains(t, output.String(), "--force")
				if op == "tag" {
					require.Contains(t, output.String(), "fly machine status")
				}
			})
		}
	}
}

func TestBlueGreenDeleteMiss(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reads  []string
		writes int
		fail   bool
	}{
		{"missing twice", []string{"missing", "missing"}, 1, true},
		{"missing then destroyed", []string{"missing", "destroyed"}, 1, false},
		{"destroying then missing", []string{"destroying", "missing"}, 1, true},
		{"stale first read", []string{"missing", "stopped", "stopped"}, 2, false},
		{"uncertain", []string{"missing", "error"}, 1, true},
		{"still destroying", []string{"destroying", "destroying"}, 1, true},
		{"finished", []string{"destroying", "destroyed"}, 1, false},
		{"changed between checks", []string{"stopped", "replacement"}, 1, true},
		{"lost stop and live machine", []string{"stopped", "stopped"}, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &mock.FlapsClient{}
			bg, m := leasedBlueMachine(t, c)
			if tc.name == "lost stop and live machine" {
				bg.stopErrors = map[string]error{m.ID: errors.New("lost response")}
				bg.stopDeadline = time.Now().Add(time.Minute)
			}
			reads, writes := 0, 0
			c.GetFunc = func(ctx context.Context, _, _ string) (*fly.Machine, error) {
				if reads >= len(tc.reads) {
					t.Error("unexpected read")
					return nil, errors.New("unexpected read")
				}
				state := tc.reads[reads]
				reads++
				switch state {
				case "missing":
					return nil, missingBlueMachine()
				case "error":
					return nil, context.DeadlineExceeded
				case "stopped":
					return lostStopSnapshot(ctx, state, m, 0, bg.aborted, func() {})
				case "replacement":
					return lostStopSnapshot(ctx, "replaced", m, 0, bg.aborted, func() {})
				}

				return &fly.Machine{ID: m.ID, Version: m.Version, State: state}, nil
			}
			c.DestroyFunc = func(_ context.Context, _ string, in fly.RemoveMachineInput, _ string) error {
				writes++
				if writes == 1 {
					return missingBlueMachine()
				}
				if in.Kill {
					t.Error("forced second delete")
				}

				return nil
			}
			err := bg.DestroyBlueMachines(t.Context())
			require.Equal(t, tc.fail, err != nil)
			require.Equal(t, len(tc.reads), reads)
			require.Equal(t, tc.writes, writes)
		})
	}
}
