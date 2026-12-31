package deploy

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
)

func passingGreen(id string, start time.Time, names ...string) *fly.Machine {
	now := time.Now()
	m := &fly.Machine{
		ID: id, Version: "v1", State: fly.MachineStateStarted, HostStatus: fly.HostStatusOk, Cordoned: true,
		Events: []*fly.MachineEvent{{Type: "start", Status: fly.MachineStateStarted, Timestamp: start.UnixMilli()}},
	}
	for _, name := range names {
		m.Checks = append(m.Checks, &fly.MachineCheckStatus{Name: name, Status: fly.Passing, UpdatedAt: &now})
	}

	return m
}

func TestBlueGreenHealthRecheck(t *testing.T) {
	const second = time.Second
	early := []time.Duration{second, 2 * second}
	regular := []time.Duration{second, 16 * second}
	fallback := []time.Duration{second, 2 * second, 16 * second}
	for _, tc := range []struct {
		name    string
		want    []time.Duration
		wantErr error
	}{
		{"ready immediately", []time.Duration{second}, nil},
		{"ready before timeout", early, nil},
		{"service checks", early, nil},
		{"mixed checks", early, nil},
		{"warning", regular, nil},
		{"critical", regular, nil},
		{"ambiguous names", regular, nil},
		{"legacy names", regular, nil},
		{"partial service checks", regular, nil},
		{"regular duplicate", regular, nil},
		{"regular unrelated", regular, nil},
		{"regular wrong version", regular, nil},
		{"regular starting", regular, nil},
		{"regular missing start", regular, nil},
		{"regular after restart", regular, nil},
		{"start no longer visible", regular, ErrWaitTimeout},
		{"short interval", []time.Duration{second, 3 * second}, nil},
		{"no results", []time.Duration{second, 2 * second, 16 * second, 31 * second}, ErrWaitTimeout},
		{"missing then critical", fallback, ErrWaitTimeout},
		{"failed recheck", fallback, nil},
		{"duplicate", fallback, nil},
		{"unrelated", fallback, nil},
		{"stale", fallback, nil},
		{"passing before start recorded", fallback, nil},
		{"missing timestamp", fallback, nil},
		{"missing start", fallback, nil},
		{"wrong machine", fallback, nil},
		{"wrong version", fallback, nil},
		{"starting", fallback, nil},
		{"unreachable", fallback, nil},
		{"uncordoned", fallback, nil},
		{"not found", fallback, nil},
		{"slow read", fallback, nil},
		{"cancel during read", early, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &mockFlapsClient{}
			bg := newBlueGreenStrategy(client, 1)
			t.Cleanup(bg.ctrlcHook.Done)
			bg.greenMachines = bg.blueMachines
			var output bytes.Buffer
			bg.io.ErrOut = &output
			bg.timeout = 20 * second
			interval := &fly.Duration{Duration: 15 * second}
			cfg := &fly.MachineConfig{Checks: map[string]fly.MachineCheck{"one": {Interval: interval}, "two": {Interval: interval}}}
			names := []string{"one", "two"}
			switch tc.name {
			case "service checks", "mixed checks", "ambiguous names", "partial service checks", "legacy names":
				http, port := "http", 8000
				cfg.Services = []fly.MachineService{{InternalPort: 8080, Checks: []fly.MachineServiceCheck{
					{Interval: interval}, {Type: &http, Port: &port, Interval: interval},
				}}}
				cfg.Checks = nil
				names = []string{"servicecheck-00-tcp-8080", "servicecheck-01-http-8080", "bg_deployments_compat-00-tcp-8080"}
				switch tc.name {
				case "legacy names":
					cfg.Checks = map[string]fly.MachineCheck{"bg_deployments_http": {}}
				case "mixed checks", "partial service checks":
					cfg.Checks = map[string]fly.MachineCheck{"one": {}}
					names = append(names, "one")
				case "ambiguous names":
					cfg.Checks = map[string]fly.MachineCheck{names[0]: {}}
				}
			case "short interval":
				interval.Duration = 2 * second
			case "ready before timeout":
				bg.timeout = 10 * second
			case "no results":
				bg.timeout = 35 * second
			}
			entry := bg.greenMachines[0]
			entry.launchInput.Config = cfg
			m := entry.leasableMachine.Machine()
			m.Config, m.Version = cfg, "v1"

			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				start := time.Now()
				var reads []time.Duration
				client.GetFunc = func(readCtx context.Context, _, id string) (*fly.Machine, error) {
					elapsed := time.Since(start)
					reads = append(reads, elapsed)
					got := passingGreen(id, start, names...)
					switch elapsed {
					case second:
						switch tc.name {
						case "critical":
							got.Checks[0].Status = fly.Critical
						case "ambiguous names":
							got.Checks = got.Checks[:1]
						case "partial service checks":
							// The compatibility copy cannot replace a missing named check.
							got.Checks = got.Checks[:3]
						case "regular duplicate":
							got.Checks[1].Name = "one"
						case "regular unrelated":
							got.Checks[1].Name = "other"
						case "regular wrong version":
							got.InstanceID = "v0"
						case "regular starting":
							got.State = "starting"
						case "regular missing start":
							got.Events = nil
						case "regular after restart":
							old := start.Add(-second)
							got.Checks[1].UpdatedAt = &old
							got.Events = []*fly.MachineEvent{
								{Type: "metadata_update", Status: "started", Timestamp: time.Now().UnixMilli()},
								got.Events[0],
								{Type: "start", Status: "started", Timestamp: start.Add(-2 * second).UnixMilli()},
							}
						case "warning", "start no longer visible":
							got.Checks[0].Status = fly.Warning
						case "ready immediately":
						default:
							got.Checks = nil
						}
					case 2 * second:
						switch tc.name {
						case "missing then critical":
							got.Checks = got.Checks[:1]
						case "failed recheck":
							got.Checks[1].Status = fly.Critical
						case "duplicate":
							got.Checks[1].Name = "one"
						case "unrelated":
							got.Checks[1].Name = "other"
						case "stale":
							old := start.Add(-second)
							got.Checks[1].UpdatedAt = &old
						case "passing before start recorded":
							got.Events = append(got.Events, &fly.MachineEvent{Type: "launch", Status: "created", Timestamp: start.Add(-second).UnixMilli()})
							stamp := start.Add(-time.Millisecond)
							got.Checks[1].UpdatedAt = &stamp
						case "missing timestamp":
							got.Checks[1].UpdatedAt = nil
						case "missing start":
							got.Events = nil
						case "wrong machine":
							got.ID = "other"
						case "wrong version":
							got.Version = "v0"
						case "starting":
							got.State = "starting"
						case "unreachable":
							got.HostStatus = fly.HostStatusUnreachable
						case "uncordoned":
							got.Cordoned = false
						case "not found":
							return nil, flaps.ErrFlapsNotFound
						case "slow read":
							<-readCtx.Done()
						case "cancel during read":
							cancel()
							<-readCtx.Done()
						}
					default:
						if tc.name == "start no longer visible" {
							got.Events = nil
							old := start.Add(-second)
							got.Checks[1].UpdatedAt = &old
						}
						if tc.name == "missing then critical" {
							got.Checks[1].Status = fly.Critical
						}
					}
					if tc.name == "no results" {
						got.Checks = nil
					}

					return got, nil
				}
				err := bg.WaitForGreenMachinesToBeHealthy(ctx)
				synctest.Wait()
				require.ErrorIs(t, err, tc.wantErr)
				require.Equal(t, tc.want, reads)
				if tc.name == "failed recheck" {
					require.Contains(t, output.String(), "1/2 passing")
				}
			})
		})
	}
}

type greenHistoryClient struct {
	*mockFlapsClient
	events []*fly.MachineEvent
	reads  int
	slow   bool
}

func (c *greenHistoryClient) GetMachineEvents(ctx context.Context, _, _ string, _ int, out any) error {
	c.reads++
	if c.slow {
		<-ctx.Done()

		return ctx.Err()
	}
	*out.(*[]*fly.MachineEvent) = c.events

	return nil
}

func TestBlueGreenHealthFirstPass(t *testing.T) {
	for _, tc := range []struct {
		name, event, state string
		metadata           int
		offset             time.Duration
		wantErr            error
	}{
		{"launch", "launch", "created", 0, -time.Millisecond, nil},
		{"restart", "restart", "starting", 0, -40 * time.Millisecond, nil},
		{"metadata during startup", "start", "starting", 1, -40 * time.Millisecond, nil},
		{"launch outside snapshot", "launch", "created", 4, -time.Millisecond, nil},
		{"start outside snapshot", "start", "starting", 5, -40 * time.Millisecond, nil},
		{"previous run", "restart", "starting", 0, -time.Second, ErrWaitTimeout},
		{"exit without a new run boundary", "exit", "stopped", 0, -40 * time.Millisecond, ErrWaitTimeout},
		{"before shutdown", "restart", "stopping", 0, -40 * time.Millisecond, ErrWaitTimeout},
		{"previous run outside snapshot", "restart", "starting", 5, -time.Second, ErrWaitTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &greenHistoryClient{mockFlapsClient: &mockFlapsClient{}}
			bg := newBlueGreenStrategy(client, 1)
			t.Cleanup(bg.ctrlcHook.Done)
			bg.greenMachines = bg.blueMachines
			bg.timeout = 45 * time.Second
			entry := bg.greenMachines[0]
			cfg := entry.launchInput.Config
			cfg.Checks = nil
			cfg.Services = []fly.MachineService{{InternalPort: 8080, Checks: []fly.MachineServiceCheck{{Interval: fly.MustParseDuration("15s")}}}}
			m := entry.leasableMachine.Machine()
			m.Config, m.Version = cfg, "v1"
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				stamp := start.Add(tc.offset)
				for i := tc.metadata; i > 0; i-- {
					client.events = append(client.events, &fly.MachineEvent{
						ID: fmt.Sprint(i), Type: "metadata_update", Status: "started",
						Timestamp: start.Add(time.Duration(i) * time.Millisecond).UnixMilli(),
					})
				}
				client.events = append(client.events, &fly.MachineEvent{ID: "started", Type: "start", Status: "started", Timestamp: start.UnixMilli()})
				if tc.name == "metadata during startup" {
					client.events = append(client.events, &fly.MachineEvent{Type: "metadata_update", Status: "starting", Timestamp: start.Add(-time.Millisecond).UnixMilli()})
				}
				client.events = append(client.events, &fly.MachineEvent{ID: "begin", Type: tc.event, Status: tc.state, Timestamp: start.Add(-300 * time.Millisecond).UnixMilli()})
				if tc.event == "restart" {
					if tc.state == "starting" {
						client.events = append(client.events, &fly.MachineEvent{Type: "exit", Status: "stopped", Timestamp: start.Add(-500 * time.Millisecond).UnixMilli()})
					}
					client.events = append(client.events, &fly.MachineEvent{Type: "start", Status: "started", Timestamp: start.Add(-time.Minute).UnixMilli()})
				}
				var polls []time.Duration
				client.GetFunc = func(_ context.Context, _, id string) (*fly.Machine, error) {
					polls = append(polls, time.Since(start))
					got := passingGreen(id, start, "servicecheck-00-tcp-8080")
					got.Events = client.events[:min(5, len(client.events))]
					// The API can mask a pre-start pass during grace, then
					// report the original timestamp while it stays passing.
					if time.Since(start) < 22*time.Second {
						got.Checks[0].Status = fly.Warning
					} else {
						got.Checks[0].UpdatedAt = &stamp
					}

					return got, nil
				}
				err := bg.WaitForGreenMachinesToBeHealthy(t.Context())
				synctest.Wait()
				require.ErrorIs(t, err, tc.wantErr)
				require.Equal(t, []time.Duration{time.Second, 16 * time.Second, 31 * time.Second}, polls)
				if tc.metadata >= 4 {
					require.Equal(t, 1, client.reads)
				} else {
					require.Zero(t, client.reads)
				}
			})
		})
	}
}

// A deploy script can uncordon a green to test it through Fly Proxy, and only
// then let its checks pass. A pass must still belong to the current run.
func TestBlueGreenHealthUncordonedGreen(t *testing.T) {
	const second = time.Second
	for _, tc := range []struct {
		name    string
		check   time.Duration // when the passing result was recorded
		version string
		wantErr error
	}{
		{"pass after uncordon", 21 * second, "v1", nil},
		{"stale pass", -second, "v1", ErrWaitTimeout},
		{"wrong version", 21 * second, "v0", ErrWaitTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &mockFlapsClient{}
			bg := newBlueGreenStrategy(client, 1)
			t.Cleanup(bg.ctrlcHook.Done)
			bg.greenMachines = bg.blueMachines
			bg.timeout = 40 * second
			entry := bg.greenMachines[0]
			cfg := entry.launchInput.Config
			cfg.Checks = nil
			cfg.Services = []fly.MachineService{{InternalPort: 8080, Checks: []fly.MachineServiceCheck{{Interval: fly.MustParseDuration("5s")}}}}
			m := entry.leasableMachine.Machine()
			m.Config, m.Version, m.Cordoned = cfg, "v1", true
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				event := func(kind, status string, at time.Duration) *fly.MachineEvent {
					return &fly.MachineEvent{Type: kind, Status: status, Timestamp: start.Add(at).UnixMilli()}
				}
				client.GetFunc = func(_ context.Context, _, id string) (*fly.Machine, error) {
					elapsed := time.Since(start)
					got := passingGreen(id, start, "servicecheck-00-tcp-8080")
					got.Version = tc.version
					got.Events = append(got.Events, event("launch", fly.MachineStateCreated, -300*time.Millisecond))
					if elapsed >= 3*second {
						got.Cordoned = false
						got.Events = append([]*fly.MachineEvent{event("uncordon", "started", 3*second)}, got.Events...)
					}
					if elapsed < 21*second {
						got.Checks[0].Status = fly.Critical

						return got, nil
					}
					got.Events = append([]*fly.MachineEvent{event("metadata_update", "started", 20*second)}, got.Events...)
					stamp := start.Add(tc.check)
					got.Checks[0].UpdatedAt = &stamp

					return got, nil
				}
				err := bg.WaitForGreenMachinesToBeHealthy(t.Context())
				synctest.Wait()
				require.ErrorIs(t, err, tc.wantErr)
				if tc.wantErr == nil {
					require.Less(t, time.Since(start), 27*second)
				}
			})
		})
	}
}

func TestBlueGreenHealthTruncatedHistory(t *testing.T) {
	for _, tc := range []struct {
		name        string
		wantPolls   int
		wantHistory int
	}{
		{"pass after metadata", 1, 0},
		{"pass before metadata", 1, 1},
		{"pass before restart", 2, 1},
		{"history changed", 2, 1},
		{"history timeout", 2, 1},
		{"deadline after 404 recovery", 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			retry := tc.name == "deadline after 404 recovery"
			client := &greenHistoryClient{mockFlapsClient: &mockFlapsClient{}, slow: tc.name == "history timeout" || retry}
			bg := newBlueGreenStrategy(client, 1)
			t.Cleanup(bg.ctrlcHook.Done)
			bg.greenMachines = bg.blueMachines
			bg.timeout = 20 * time.Second
			if retry {
				bg.timeout = 1750 * time.Millisecond
			}
			entry := bg.greenMachines[0]
			cfg := entry.launchInput.Config
			cfg.Checks["check1"] = fly.MachineCheck{Interval: fly.MustParseDuration("15s")}
			m := entry.leasableMachine.Machine()
			m.Config, m.Version = cfg, "v1"

			synctest.Test(t, func(t *testing.T) {
				now := time.Now()
				start := now.Add(-time.Minute)
				var polls []time.Duration
				client.GetFunc = func(_ context.Context, _, id string) (*fly.Machine, error) {
					polls = append(polls, time.Since(now))
					if retry && len(polls) == 1 {
						return nil, flaps.ErrFlapsNotFound
					}
					got := passingGreen(id, start, "check1")
					client.events = got.Events
					for i, key := range []string{"a", "b", "c", "d", "e"} {
						event := &fly.MachineEvent{ID: key, Type: "metadata_update", Status: "started", Timestamp: start.Add(time.Duration(i+1) * time.Second).UnixMilli()}
						client.events = append([]*fly.MachineEvent{event}, client.events...)
					}
					got.Events = client.events[:5]
					if (len(polls) == 1 || retry) && tc.name != "pass after metadata" {
						stamp := start.Add(time.Millisecond)
						switch tc.name {
						case "pass before restart":
							stamp = start.Add(-time.Second)
						case "history changed":
							client.events = append([]*fly.MachineEvent{{ID: "new", Status: "started"}}, client.events...)
						}
						got.Checks[0].UpdatedAt = &stamp
					}

					return got, nil
				}
				err := bg.WaitForGreenMachinesToBeHealthy(t.Context())
				synctest.Wait()
				require.Equal(t, tc.wantHistory, client.reads)
				if retry {
					require.ErrorIs(t, err, ErrWaitTimeout)
					require.NotErrorIs(t, err, flaps.ErrFlapsNotFound)
					require.Equal(t, []time.Duration{time.Second, 1500 * time.Millisecond}, polls)
					return
				}
				require.NoError(t, err)
				require.Equal(t, []time.Duration{time.Second, 16 * time.Second}[:tc.wantPolls], polls)
			})
		})
	}
}

func TestBlueGreenHealthRecheckWithAnotherMachine(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wantErr error
	}{
		{"verified sibling", nil},
		{"partial sibling", ErrWaitTimeout},
		{"slow sibling", ErrWaitTimeout},
		{"partial sibling then critical", ErrWaitTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &mockFlapsClient{}
			bg := newBlueGreenStrategy(client, 2)
			t.Cleanup(bg.ctrlcHook.Done)
			bg.greenMachines = bg.blueMachines
			bg.timeout = 20 * time.Second
			for _, entry := range bg.greenMachines {
				cfg := entry.launchInput.Config
				cfg.Checks["check1"] = fly.MachineCheck{Interval: &fly.Duration{Duration: 15 * time.Second}}
				cfg.Checks["check2"] = fly.MachineCheck{}
				m := entry.leasableMachine.Machine()
				m.Config, m.Version = cfg, "v1"
			}
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				client.GetFunc = func(_ context.Context, _, id string) (*fly.Machine, error) {
					got := passingGreen(id, start, "check1", "check2")
					elapsed := time.Since(start)
					if id == "1" {
						switch elapsed {
						case time.Second:
							got.Checks = nil
						case 16 * time.Second:
							if tc.name == "partial sibling then critical" {
								// This pass must not release the fleet while a check is missing.
								return got, nil
							}
							// The slow sibling passes while this regular poll is in flight.
							time.Sleep(time.Second)
							got.Checks[0].Status = fly.Critical
						}
					} else if elapsed == time.Second {
						switch tc.name {
						case "partial sibling", "partial sibling then critical":
							got.Checks = got.Checks[:1]
						case "slow sibling":
							got.Checks[0].Status = fly.Critical
						}
					} else if tc.name == "partial sibling then critical" {
						got.Checks[1].Status = fly.Critical
					}

					return got, nil
				}
				require.ErrorIs(t, bg.WaitForGreenMachinesToBeHealthy(t.Context()), tc.wantErr)
			})
		})
	}
}
