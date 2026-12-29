package deploy

import (
	"context"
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
		{"short interval", []time.Duration{second, 3 * second}, nil},
		{"no results", []time.Duration{second, 2 * second, 16 * second, 31 * second}, ErrWaitTimeout},
		{"missing then critical", fallback, ErrWaitTimeout},
		{"failed recheck", fallback, nil},
		{"duplicate", fallback, nil},
		{"unrelated", fallback, nil},
		{"stale", fallback, nil},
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
			bg.timeout = 20 * second
			interval := &fly.Duration{Duration: 15 * second}
			cfg := &fly.MachineConfig{Checks: map[string]fly.MachineCheck{"one": {Interval: interval}, "two": {Interval: interval}}}
			names := []string{"one", "two"}
			switch tc.name {
			case "service checks", "mixed checks", "ambiguous names":
				http, port := "http", 8000
				cfg.Services = []fly.MachineService{{InternalPort: 8080, Checks: []fly.MachineServiceCheck{
					{Interval: interval}, {Type: &http, Port: &port, Interval: interval},
				}}}
				cfg.Checks = nil
				names = []string{"servicecheck-00-tcp-8080", "servicecheck-01-http-8080", "bg_deployments_compat-00-tcp-8080"}
				switch tc.name {
				case "mixed checks":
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
						case "warning":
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
							// The slow sibling passes while this regular poll is in flight.
							time.Sleep(time.Second)
							got.Checks[0].Status = fly.Critical
						}
					} else if elapsed == time.Second {
						switch tc.name {
						case "partial sibling":
							got.Checks = got.Checks[:1]
						case "slow sibling":
							got.Checks[0].Status = fly.Critical
						}
					}

					return got, nil
				}
				require.ErrorIs(t, bg.WaitForGreenMachinesToBeHealthy(t.Context()), tc.wantErr)
			})
		})
	}
}
