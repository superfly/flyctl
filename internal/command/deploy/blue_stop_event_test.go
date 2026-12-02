package deploy

import (
	"context"
	"errors"
	"fmt"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/machine"
	"golang.org/x/net/http2"
	"testing"
	"time"
)

type guardedBlueFixture struct {
	*mockFlapsClient
	current               fly.Machine
	scenario              string
	posts, exits, deletes int
	historyLimit          int
	gets                  int
}

func (c *guardedBlueFixture) Get(context.Context, string, string) (*fly.Machine, error) {
	c.gets++
	if c.scenario == "rate-limited-wait" && c.gets <= 2 {
		return nil, &flaps.FlapsError{ResponseStatusCode: 429}
	}
	if c.scenario == "slow-stop" && c.gets == 3 && c.current.State == "stopping" {
		c.transition("slow-exit", "exit", "stopped")
	}
	if c.scenario == "gone-before-anchor" && c.posts == 0 {
		return nil, &flaps.FlapsError{ResponseStatusCode: 404}
	}
	if c.scenario == "destroy-response-lost" && c.deletes > 0 {
		if c.current.State == "destroying" {
			m := c.current
			c.current.State = "destroyed"
			return &m, nil
		}
		return nil, &flaps.FlapsError{ResponseStatusCode: 404}
	}
	m := c.current
	if len(m.Events) > 5 {
		m.Events = m.Events[:5]
	}
	return &m, nil
}
func (c *guardedBlueFixture) GetMachineEvents(ctx context.Context, app, id string, limit int, out any) error {
	c.historyLimit = limit
	*out.(*[]*fly.MachineEvent) = c.current.Events
	return nil
}
func (c *guardedBlueFixture) transition(id, kind, state string) {
	c.current.State = state
	c.current.Events = append([]*fly.MachineEvent{{ID: id, Type: kind, Status: state}}, c.current.Events...)
}
func (c *guardedBlueFixture) shutdown() {
	c.transition("stop", "stop", "stopping")
	c.transition("exit", "exit", "stopped")
	c.exits++
}
func (c *guardedBlueFixture) Stop(ctx context.Context, app string, in fly.StopMachineInput, nonce string) error {
	c.posts++
	if in.AtEvent == nil || in.AtEvent.Version != c.current.Version || in.AtEvent.EventID != c.current.Events[0].ID {
		return errors.New("incorrect stop guard")
	}
	if c.posts == 1 {
		switch c.scenario {
		case "clean":
			c.shutdown()
			return nil
		case "accepted":
			c.shutdown()
		case "restart":
			c.shutdown()
			c.transition("new-start", "start", "started")
		case "replacement":
			c.current.Version = "replacement"
		case "extended-history":
			for i := 0; i < 9; i++ {
				c.transition(fmt.Sprint(i), "metadata_update", "started")
			}
		}
		return http2.StreamError{Code: http2.ErrCodeInternal, Cause: errors.New("received from peer")}
	}
	c.shutdown()
	if c.scenario == "concurrent-accept" {
		return &flaps.FlapsError{ResponseStatusCode: 412}
	}
	return nil
}

func TestRestartBeforeFirstStopUsesFreshEventAnchor(t *testing.T) {
	c := &guardedBlueFixture{mockFlapsClient: &mockFlapsClient{}, scenario: "clean"}
	c.current = fly.Machine{ID: "blue", Version: "v1", HostStatus: fly.HostStatusOk, SupportsEventTeardown: true}
	c.transition("listed-start", "start", "started")
	original := c.current
	c.transition("crash-exit", "exit", "stopped")
	c.transition("policy-restart", "start", "started")

	bg := newBlueGreenStrategy(c, 1)
	bg.blueMachines[0].leasableMachine = machine.NewLeasableMachine(c, bg.io, bg.app.Name, &original, false)
	require.NoError(t, bg.StopBlueMachines(t.Context()))
	require.Equal(t, 1, c.posts)
	require.Equal(t, "stopped", c.current.State)
	require.NoError(t, bg.DestroyBlueMachines(t.Context()))
	require.Equal(t, 1, c.deletes)
}

func TestStoppedBlueStartedBeforeTeardownIsStoppedAtFreshEvent(t *testing.T) {
	c := &guardedBlueFixture{mockFlapsClient: &mockFlapsClient{}, scenario: "clean"}
	c.current = fly.Machine{ID: "blue", Version: "v1", HostStatus: fly.HostStatusOk, SupportsEventTeardown: true}
	c.transition("listed-exit", "exit", "stopped")
	original := c.current
	c.transition("proxy-start", "start", "started")

	bg := newBlueGreenStrategy(c, 1)
	bg.blueMachines[0].leasableMachine = machine.NewLeasableMachine(c, bg.io, bg.app.Name, &original, false)
	require.NoError(t, bg.StopBlueMachines(t.Context()))
	require.Equal(t, 1, c.posts)
	require.Equal(t, "stopped", c.current.State)
	require.NoError(t, bg.DestroyBlueMachines(t.Context()))
	require.Equal(t, 1, c.deletes)
}

type oldWorkerResetFixture struct {
	*mockFlapsClient
	stops int
}

func (c *oldWorkerResetFixture) Stop(context.Context, string, fly.StopMachineInput, string) error {
	c.stops++
	return http2.StreamError{Code: http2.ErrCodeInternal, Cause: errors.New("received from peer")}
}

func TestOldWorkerDroppedStopKeepsLegacyBehavior(t *testing.T) {
	c := &oldWorkerResetFixture{mockFlapsClient: &mockFlapsClient{}}
	original := fly.Machine{
		ID: "blue", Version: "v1", State: "started", HostStatus: fly.HostStatusOk,
		Events: []*fly.MachineEvent{{ID: "listed-start", Type: "start", Status: "started"}},
	}
	bg := newBlueGreenStrategy(c, 1)
	bg.blueMachines[0].leasableMachine = machine.NewLeasableMachine(c, bg.io, bg.app.Name, &original, false)
	require.NoError(t, bg.StopBlueMachines(t.Context()))
	require.Equal(t, 1, c.stops)
}

func TestGuardedTeardownNeverFallsBackBeforeAnchor(t *testing.T) {
	for _, scenario := range []string{"replacement-before-anchor", "gone-before-anchor"} {
		t.Run(scenario, func(t *testing.T) {
			c := &guardedBlueFixture{mockFlapsClient: &mockFlapsClient{}, scenario: scenario}
			c.current = fly.Machine{ID: "blue", Version: "v1", HostStatus: fly.HostStatusOk, SupportsEventTeardown: true}
			c.transition("listed-start", "start", "started")
			original := c.current
			if scenario == "replacement-before-anchor" {
				c.current.Version = "v2"
			}
			bg := newBlueGreenStrategy(c, 1)
			bg.blueMachines[0].leasableMachine = machine.NewLeasableMachine(c, bg.io, bg.app.Name, &original, false)
			err := bg.StopBlueMachines(t.Context())
			if scenario == "replacement-before-anchor" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.NoError(t, bg.WaitForBlueMachinesToBeStopped(t.Context()))
			}
			require.NoError(t, bg.DestroyBlueMachines(t.Context()))
			require.Zero(t, c.posts)
			require.Zero(t, c.deletes)
		})
	}
}

type guardedBatchFixture struct {
	*mockFlapsClient
	machines map[string]*fly.Machine
	posts    map[string]int
	deletes  map[string]int
}

func (c *guardedBatchFixture) Get(_ context.Context, _, id string) (*fly.Machine, error) {
	m := *c.machines[id]
	return &m, nil
}

func (c *guardedBatchFixture) Stop(_ context.Context, _ string, in fly.StopMachineInput, _ string) error {
	m := c.machines[in.ID]
	if in.AtEvent == nil || in.AtEvent.Version != m.Version || in.AtEvent.EventID != m.Events[0].ID {
		return errors.New("incorrect stop guard")
	}
	c.posts[in.ID]++
	m.State = "stopped"
	m.Events = append([]*fly.MachineEvent{{ID: in.ID + "-exit", Type: "exit", Status: "stopped"}, {ID: in.ID + "-stop", Type: "stop", Status: "stopping"}}, m.Events...)
	return nil
}

func (c *guardedBatchFixture) Destroy(_ context.Context, _ string, in fly.RemoveMachineInput, _ string) error {
	m := c.machines[in.ID]
	if in.AtEvent == nil || in.AtEvent.Version != m.Version || in.AtEvent.EventID != m.Events[0].ID {
		return errors.New("incorrect destroy guard")
	}
	c.deletes[in.ID]++
	return nil
}

func TestGuardedBatchCleansHealthySiblingAfterConflict(t *testing.T) {
	c := &guardedBatchFixture{
		mockFlapsClient: &mockFlapsClient{},
		machines:        map[string]*fly.Machine{},
		posts:           map[string]int{},
		deletes:         map[string]int{},
	}
	originals := make([]fly.Machine, 2)
	for i, id := range []string{"healthy", "replaced"} {
		c.machines[id] = &fly.Machine{ID: id, Version: "v1", State: "started", HostStatus: fly.HostStatusOk, SupportsEventTeardown: true, Events: []*fly.MachineEvent{{ID: id + "-start", Type: "start", Status: "started"}}}
		originals[i] = *c.machines[id]
	}
	c.machines["replaced"].Version = "v2"
	bg := newBlueGreenStrategy(c, 2)
	for i := range originals {
		bg.blueMachines[i].leasableMachine = machine.NewLeasableMachine(c, bg.io, bg.app.Name, &originals[i], false)
	}
	require.Error(t, bg.StopBlueMachines(t.Context()))
	require.NoError(t, bg.WaitForBlueMachinesToBeStopped(t.Context()))
	require.NoError(t, bg.DestroyBlueMachines(t.Context()))
	require.Equal(t, 1, c.posts["healthy"])
	require.Equal(t, 1, c.deletes["healthy"])
	require.Zero(t, c.posts["replaced"])
	require.Zero(t, c.deletes["replaced"])
}

func TestGuardedWaitPacesAndRetriesReads(t *testing.T) {
	for _, scenario := range []string{"rate-limited-wait", "slow-stop"} {
		t.Run(scenario, func(t *testing.T) {
			c := &guardedBlueFixture{mockFlapsClient: &mockFlapsClient{}, scenario: scenario}
			c.current = fly.Machine{ID: "blue", Version: "v1", HostStatus: fly.HostStatusOk, SupportsEventTeardown: true}
			if scenario == "slow-stop" {
				c.transition("anchor-stop", "stop", "stopping")
			} else {
				c.transition("anchor-exit", "exit", "stopped")
			}
			bg := newBlueGreenStrategy(c, 1)
			bg.timeout = 5 * time.Second
			gm := bg.blueMachines[0]
			gm.guardedTeardown = true
			gm.stopAnchor = &c.current
			started := time.Now()
			require.NoError(t, bg.waitForGuardedBlue(t.Context(), gm))
			require.GreaterOrEqual(t, time.Since(started), 2*time.Second)
		})
	}
}

func TestGuardedWaitCollectsEveryPromptFailure(t *testing.T) {
	c := &guardedBatchFixture{mockFlapsClient: &mockFlapsClient{}, machines: map[string]*fly.Machine{}, posts: map[string]int{}, deletes: map[string]int{}}
	bg := newBlueGreenStrategy(c, 2)
	for i, id := range []string{"first", "second"} {
		original := &fly.Machine{ID: id, Version: "v1", State: "stopping", HostStatus: fly.HostStatusOk, SupportsEventTeardown: true, Events: []*fly.MachineEvent{{ID: id + "-stop", Type: "stop", Status: "stopping"}}}
		current := *original
		current.Version = "v2"
		c.machines[id] = &current
		bg.blueMachines[i].leasableMachine = machine.NewLeasableMachine(c, bg.io, bg.app.Name, original, false)
		bg.blueMachines[i].guardedTeardown = true
		bg.blueMachines[i].stopAnchor = original
	}
	err := bg.WaitForBlueMachinesToBeStopped(t.Context())
	require.Error(t, err)
	require.ErrorContains(t, err, "first")
	require.ErrorContains(t, err, "second")
}
func (c *guardedBlueFixture) Destroy(ctx context.Context, app string, in fly.RemoveMachineInput, nonce string) error {
	if in.Kill || in.AtEvent == nil || in.AtEvent.Version != c.current.Version || in.AtEvent.EventID != c.current.Events[0].ID {
		return errors.New("incorrect destroy guard")
	}
	c.deletes++
	if c.scenario == "destroy-response-lost" {
		c.transition("destroy", "destroy", "destroying")
		return http2.StreamError{Code: http2.ErrCodeInternal, Cause: errors.New("received from peer")}
	}
	return nil
}
func TestBlueStopAtEvent(t *testing.T) {
	for _, scenario := range []string{"dropped", "accepted", "concurrent-accept", "restart", "replacement", "restart-before-destroy", "extended-history", "destroy-response-lost"} {
		t.Run(scenario, func(t *testing.T) {
			c := &guardedBlueFixture{mockFlapsClient: &mockFlapsClient{}, scenario: scenario}
			c.current = fly.Machine{ID: "blue", Version: "v1", HostStatus: fly.HostStatusOk, SupportsEventTeardown: true}
			c.transition("original", "start", "started")
			original := c.current
			bg := newBlueGreenStrategy(c, 1)
			gm := bg.blueMachines[0]
			gm.leasableMachine = machine.NewLeasableMachine(c, bg.io, bg.app.Name, &original, false)
			err := bg.StopBlueMachines(t.Context())
			if scenario == "restart" || scenario == "replacement" {
				require.Error(t, err)
				require.Equal(t, 1, c.posts)
				require.Zero(t, c.deletes)
				require.Equal(t, "started", c.current.State)
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, c.exits)
			if scenario == "restart-before-destroy" {
				c.transition("again", "start", "started")
				require.Error(t, bg.DestroyBlueMachines(t.Context()))
				require.Zero(t, c.deletes)
				return
			}
			require.NoError(t, bg.DestroyBlueMachines(t.Context()))
			require.Equal(t, 1, c.deletes)
			if scenario == "extended-history" {
				require.Equal(t, 50, c.historyLimit)
			}
			if scenario == "accepted" {
				require.Equal(t, 1, c.posts)
			} else {
				require.Equal(t, 2, c.posts)
			}
		})
	}
}

func TestAlreadyStoppedBlueGuard(t *testing.T) {
	for _, change := range []string{"unchanged", "restart", "replacement", "restart-and-stop"} {
		t.Run(change, func(t *testing.T) {
			c := &guardedBlueFixture{mockFlapsClient: &mockFlapsClient{}}
			c.current = fly.Machine{ID: "blue", Version: "v1", HostStatus: fly.HostStatusOk, SupportsEventTeardown: true}
			c.transition("original-exit", "exit", "stopped")
			original := c.current
			bg := newBlueGreenStrategy(c, 1)
			bg.blueMachines[0].leasableMachine = machine.NewLeasableMachine(c, bg.io, bg.app.Name, &original, false)
			require.NoError(t, bg.StopBlueMachines(t.Context()))
			require.Zero(t, c.posts)
			switch change {
			case "restart":
				c.transition("new-start", "start", "started")
			case "replacement":
				c.current.Version = "v2"
			case "restart-and-stop":
				c.transition("new-start", "start", "started")
				c.shutdown()
			}
			err := bg.DestroyBlueMachines(t.Context())
			if change == "unchanged" {
				require.NoError(t, err)
				require.Equal(t, 1, c.deletes)
			} else {
				require.Error(t, err)
				require.Zero(t, c.deletes)
			}
		})
	}
}
