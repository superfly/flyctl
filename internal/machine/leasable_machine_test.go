package machine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/statuslogger"
	"github.com/superfly/flyctl/iostreams"
)

// newTestLeasableMachine creates a leasableMachine wired to the provided
// flaps mock and seeded with the given fly.Machine value.
func newTestLeasableMachine(client *mock.FlapsClient, m *fly.Machine) *leasableMachine {
	ios, _, _, _ := iostreams.Test()

	return &leasableMachine{
		flapsClient: client,
		io:          ios,
		colorize:    ios.ColorScheme(),
		appName:     "test-app",
		machine:     m,
		machineID:   m.ID,
		retryDelay:  func(time.Duration) time.Duration { return time.Millisecond },
	}
}

// passingGetFunc returns a Get function that always responds with a machine
// whose named check is in the Passing state.
func passingGetFunc(checkName string) func(context.Context, string, string) (*fly.Machine, error) {
	return func(_ context.Context, _ string, machineID string) (*fly.Machine, error) {
		return &fly.Machine{
			ID:    machineID,
			State: fly.MachineStateStarted,
			Checks: []*fly.MachineCheckStatus{
				{Name: checkName, Status: fly.Passing},
			},
		}, nil
	}
}

// failingGetFunc returns a Get function that always responds with a machine
// whose named check is in the Critical (failing) state.
func failingGetFunc(checkName string) func(context.Context, string, string) (*fly.Machine, error) {
	return func(_ context.Context, _ string, machineID string) (*fly.Machine, error) {
		return &fly.Machine{
			ID:    machineID,
			State: fly.MachineStateStarted,
			Checks: []*fly.MachineCheckStatus{
				{Name: checkName, Status: fly.Critical},
			},
		}, nil
	}
}

// TestWaitForHealthchecksToPass_NilConfig verifies that a machine with a nil
// Config does not panic and returns immediately (no checks = nothing to wait for).
func TestWaitForHealthchecksToPass_NilConfig(t *testing.T) {
	client := &mock.FlapsClient{}
	lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1", Config: nil})

	err := lm.WaitForHealthchecksToPass(context.Background(), 5*time.Second)
	assert.NoError(t, err)
}

// TestWaitForHealthchecksToPass_NoConfiguredChecks verifies that a machine
// with an empty Config (no checks defined) returns immediately without
// calling the API at all.
func TestWaitForHealthchecksToPass_NoConfiguredChecks(t *testing.T) {
	getCalls := atomic.Int32{}
	client := &mock.FlapsClient{
		GetFunc: func(ctx context.Context, appName, machineID string) (*fly.Machine, error) {
			getCalls.Add(1)

			return &fly.Machine{ID: machineID}, nil
		},
	}

	lm := newTestLeasableMachine(client, &fly.Machine{
		ID:     "m1",
		Config: &fly.MachineConfig{}, // no checks
	})

	err := lm.WaitForHealthchecksToPass(context.Background(), 5*time.Second)
	assert.NoError(t, err)
	assert.Equal(t, int32(0), getCalls.Load(), "Get should not be called when no checks are configured")
}

// TestWaitForHealthchecksToPass_TotalZeroDoesNotPass verifies that when the
// platform has not yet reported any check results (Total == 0), the function
// keeps waiting instead of exiting early.
//
// Prior to the fix, AllPassing() returned true vacuously when Total == 0
// (because 0 == 0), causing the function to exit immediately on the very
// first poll before any real check result arrived.
func TestWaitForHealthchecksToPass_TotalZeroDoesNotPass(t *testing.T) {
	calls := atomic.Int32{}
	client := &mock.FlapsClient{
		GetFunc: func(ctx context.Context, appName, machineID string) (*fly.Machine, error) {
			n := calls.Add(1)
			if n == 1 {
				// First poll: platform hasn't reported any results yet.
				return &fly.Machine{
					ID:     machineID,
					State:  fly.MachineStateStarted,
					Checks: []*fly.MachineCheckStatus{}, // Total == 0
				}, nil
			}
			// Second poll: checks are now passing.
			return &fly.Machine{
				ID:    machineID,
				State: fly.MachineStateStarted,
				Checks: []*fly.MachineCheckStatus{
					{Name: "alive", Status: fly.Passing},
				},
			}, nil
		},
	}

	lm := newTestLeasableMachine(client, &fly.Machine{
		ID: "m1",
		Config: &fly.MachineConfig{
			Checks: map[string]fly.MachineCheck{"alive": {}},
		},
	})

	err := lm.WaitForHealthchecksToPass(context.Background(), 10*time.Second)
	assert.NoError(t, err)
	assert.GreaterOrEqual(t, calls.Load(), int32(2),
		"should poll at least twice: once with no results, once with passing results")
}

// TestWaitForHealthchecksToPass_PassesWhenAllChecksPass verifies the happy
// path: configured checks, platform reports them as passing → returns nil.
func TestWaitForHealthchecksToPass_PassesWhenAllChecksPass(t *testing.T) {
	client := &mock.FlapsClient{GetFunc: passingGetFunc("alive")}

	lm := newTestLeasableMachine(client, &fly.Machine{
		ID: "m1",
		Config: &fly.MachineConfig{
			Checks: map[string]fly.MachineCheck{"alive": {}},
		},
	})

	err := lm.WaitForHealthchecksToPass(context.Background(), 5*time.Second)
	assert.NoError(t, err)
}

// TestWaitForHealthchecksToPass_TimesOutWhenChecksFail verifies that when
// checks are configured but consistently failing, the function eventually
// returns a timeout error rather than hanging forever.
func TestWaitForHealthchecksToPass_TimesOutWhenChecksFail(t *testing.T) {
	client := &mock.FlapsClient{GetFunc: failingGetFunc("alive")}

	lm := newTestLeasableMachine(client, &fly.Machine{
		ID: "m1",
		Config: &fly.MachineConfig{
			Checks: map[string]fly.MachineCheck{"alive": {}},
		},
	})

	err := lm.WaitForHealthchecksToPass(context.Background(), 50*time.Millisecond)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestWaitForHealthchecksToPass_CanceledDuringSuccessfulRead(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	client := &mock.FlapsClient{GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
		cancel()
		return &fly.Machine{}, nil
	}}
	lm := newTestLeasableMachine(client, &fly.Machine{
		ID: "m1",
		Config: &fly.MachineConfig{
			Checks: map[string]fly.MachineCheck{"alive": {}},
		},
	})

	err := lm.WaitForHealthchecksToPass(ctx, time.Minute)
	assert.ErrorIs(t, err, context.Canceled)
}

// TestWaitForHealthchecksToPass_ServiceChecksAreIncluded verifies that
// service-level checks (Config.Services[*].Checks) are counted as configured
// checks, not just top-level Config.Checks.
func TestWaitForHealthchecksToPass_ServiceChecksAreIncluded(t *testing.T) {
	getCalls := atomic.Int32{}
	client := &mock.FlapsClient{
		GetFunc: func(ctx context.Context, appName, machineID string) (*fly.Machine, error) {
			getCalls.Add(1)

			return &fly.Machine{
				ID:    machineID,
				State: fly.MachineStateStarted,
				Checks: []*fly.MachineCheckStatus{
					{Name: "servicecheck-00-http-8080", Status: fly.Passing},
				},
			}, nil
		},
	}

	lm := newTestLeasableMachine(client, &fly.Machine{
		ID: "m1",
		Config: &fly.MachineConfig{
			// No top-level checks; only a service-level check.
			Services: []fly.MachineService{
				{
					Checks: []fly.MachineServiceCheck{
						{Type: fly.StringPointer("http")},
					},
				},
			},
		},
	})

	err := lm.WaitForHealthchecksToPass(context.Background(), 5*time.Second)
	assert.NoError(t, err)
	assert.Greater(t, getCalls.Load(), int32(0), "Get should be called to poll service checks")
}

// TestWaitForHealthchecksToPass_ToleratesTransientGetErrors verifies the
// poll loop keeps going when flaps returns a transient error (408 / 5xx /
// network hiccup). Before the fix a single transient blip during health
// polling would abort the entire wait — and, therefore, the deploy.
func TestWaitForHealthchecksToPass_ToleratesTransientGetErrors(t *testing.T) {
	calls := atomic.Int32{}
	client := &mock.FlapsClient{
		GetFunc: func(ctx context.Context, appName, machineID string) (*fly.Machine, error) {
			n := calls.Add(1)
			if n <= 2 {
				return nil, &flaps.FlapsError{
					OriginalError:      fmt.Errorf("upstream timeout"),
					ResponseStatusCode: http.StatusRequestTimeout,
					ResponseBody:       []byte("upstream timeout"),
				}
			}

			return &fly.Machine{
				ID:    machineID,
				State: fly.MachineStateStarted,
				Checks: []*fly.MachineCheckStatus{
					{Name: "alive", Status: fly.Passing},
				},
			}, nil
		},
	}

	lm := newTestLeasableMachine(client, &fly.Machine{
		ID: "m1",
		Config: &fly.MachineConfig{
			Checks: map[string]fly.MachineCheck{"alive": {}},
		},
	})

	err := lm.WaitForHealthchecksToPass(context.Background(), 10*time.Second)
	assert.NoError(t, err, "transient Get errors during health polling must not abort the wait")
	assert.GreaterOrEqual(t, calls.Load(), int32(3),
		"should poll past the two transient 408s and see the passing status")
}

// TestWaitForHealthchecksToPass_NonTransientErrorSurfaces verifies the wait
// loop still fails fast on genuinely permanent errors — we don't want to
// keep hammering flaps for something that will never succeed.
func TestWaitForHealthchecksToPass_NonTransientErrorSurfaces(t *testing.T) {
	calls := atomic.Int32{}
	client := &mock.FlapsClient{
		GetFunc: func(ctx context.Context, appName, machineID string) (*fly.Machine, error) {
			calls.Add(1)

			return nil, &flaps.FlapsError{
				OriginalError:      fmt.Errorf("forbidden"),
				ResponseStatusCode: http.StatusForbidden,
				ResponseBody:       []byte("forbidden"),
			}
		},
	}

	lm := newTestLeasableMachine(client, &fly.Machine{
		ID: "m1",
		Config: &fly.MachineConfig{
			Checks: map[string]fly.MachineCheck{"alive": {}},
		},
	})

	err := lm.WaitForHealthchecksToPass(context.Background(), 5*time.Second)
	assert.Error(t, err, "non-transient errors must be surfaced, not retried indefinitely")
	assert.Equal(t, int32(1), calls.Load(), "non-transient errors must fail on the first poll")
}

// TestWaitForEventType_ToleratesTransientGetErrors is the event-poll analogue
// of the health-check tolerance test.
func TestWaitForEventType_ToleratesTransientGetErrors(t *testing.T) {
	calls := atomic.Int32{}
	client := &mock.FlapsClient{
		GetFunc: func(ctx context.Context, appName, machineID string) (*fly.Machine, error) {
			n := calls.Add(1)
			if n <= 2 {
				return nil, &flaps.FlapsError{
					OriginalError:      fmt.Errorf("upstream timeout"),
					ResponseStatusCode: http.StatusRequestTimeout,
					ResponseBody:       []byte("upstream timeout"),
				}
			}

			return &fly.Machine{
				ID: machineID,
				Events: []*fly.MachineEvent{
					{Type: "exit"},
				},
			}, nil
		},
	}

	lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
	ev, err := lm.WaitForEventType(context.Background(), "exit", 10*time.Second, false)
	assert.NoError(t, err, "transient Get errors during event polling must not abort the wait")
	assert.NotNil(t, ev)
	assert.GreaterOrEqual(t, calls.Load(), int32(3))
}

// Ensure the mock satisfies the interface at compile time.
var _ LeasableMachine = &leasableMachine{}

// Compile-time check: mock.FlapsClient must satisfy flapsutil.FlapsClient.
// (Imported indirectly; checked via the flaps package type.)
var _ interface {
	GetApp(context.Context, string) (*flaps.App, error)
} = &mock.FlapsClient{}

// notFoundErr mimics flaps' response for a machine it doesn't know about yet.
func notFoundErr() error {
	return &flaps.FlapsError{
		OriginalError:      fmt.Errorf("machine not found"),
		ResponseStatusCode: http.StatusNotFound,
		ResponseBody:       []byte("machine not found"),
	}
}

// startedMachine returns a machine that launched and started long enough ago
// to pass smoke checks.
func startedMachine(machineID string) *fly.Machine {
	startedAt := time.Now().Add(-time.Minute).UnixMilli()

	return &fly.Machine{
		ID: machineID,
		Events: []*fly.MachineEvent{
			{Type: "start", Timestamp: startedAt},
			{Type: "launch", Timestamp: startedAt - 1000},
		},
	}
}

// TestWaitForSmokeChecksToPass_ToleratesNotFound verifies that 404s right
// after machine creation are retried until flaps sees the machine.
func TestWaitForSmokeChecksToPass_ToleratesNotFound(t *testing.T) {
	calls := atomic.Int32{}
	client := &mock.FlapsClient{
		GetFunc: func(ctx context.Context, appName, machineID string) (*fly.Machine, error) {
			if calls.Add(1) <= 2 {
				return nil, notFoundErr()
			}

			return startedMachine(machineID), nil
		},
	}

	lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})

	err := lm.WaitForSmokeChecksToPass(t.Context())
	assert.NoError(t, err, "404s for a just-created machine must not fail smoke checks")
	assert.Equal(t, int32(3), calls.Load(), "should poll past the two 404s and see the started machine")
}

// Ensure smoke checks catch a second crash reported after the original window
// while allowing a single transient failure to recover.
func TestSmokeCheckRestart(t *testing.T) {
	for _, tc := range []struct {
		name     string
		wantErr  string
		wantWait time.Duration
		second   *fly.MachineExitEvent
	}{
		{"crash loop", "appears to be crashing", 11 * time.Second, &fly.MachineExitEvent{ExitCode: 1, Restarting: true}},
		{"retries exhausted", "appears to be crashing", 11 * time.Second, &fly.MachineExitEvent{ExitCode: 1}},
		{"first exit truncated", "appears to be crashing", 11 * time.Second, &fly.MachineExitEvent{ExitCode: 1}},
		{"stop after restart", "", 20 * time.Second, &fly.MachineExitEvent{ExitCode: 1, RequestedStop: true}},
		{"clean exit after restart", "", 20 * time.Second, &fly.MachineExitEvent{}},
		{"already recovered", "", 10 * time.Second, nil},
		{"recovered", "", 18 * time.Second, nil},
		{"truncated history", "", 20 * time.Second, nil},
		{"canceled", "context canceled", 11 * time.Second, nil},
		{"requested stop", "", 10 * time.Second, nil},
		{"previous launch", "", 10 * time.Second, nil},
		{"other version", "", 10 * time.Second, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				target := fly.Machine{ID: "m1", Version: "v1", State: fly.MachineStateStarted, HostStatus: fly.HostStatusOk}
				begin := time.Now()
				launch := begin
				if tc.name == "already recovered" {
					launch = launch.Add(-time.Minute)
				}
				client := &mock.FlapsClient{GetFunc: func(ctx context.Context, app, id string) (*fly.Machine, error) {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					m := target
					m.Events = []*fly.MachineEvent{
						{Type: "start", Timestamp: launch.UnixMilli()},
						{Type: "launch", Timestamp: launch.Add(-time.Second).UnixMilli()},
					}
					elapsed := time.Since(launch)
					if elapsed < 5*time.Second {
						return &m, nil
					}
					exit := &fly.MachineExitEvent{ExitCode: 1, Restarting: true, RequestedStop: tc.name == "requested stop"}
					req := &fly.MachineRequest{RestartCount: 1, ExitEvent: exit}
					event := &fly.MachineEvent{ID: "first", Type: "exit", Timestamp: launch.Add(5 * time.Second).UnixMilli(), Request: req}
					if tc.name == "previous launch" {
						req.RestartCount = 2
						event.Timestamp = begin.Add(-2 * time.Second).UnixMilli()
						m.Events = append(m.Events, event)
						return &m, nil
					}
					if tc.name == "other version" {
						req.RestartCount = 2
						m.Version = "v0"
					}
					m.Events = append([]*fly.MachineEvent{event}, m.Events...)
					if elapsed < 7*time.Second {
						m.State = "starting"
						return &m, nil
					}
					start := &fly.MachineEvent{Type: "start", Status: "started", Timestamp: launch.Add(7 * time.Second).UnixMilli()}
					m.Events = append([]*fly.MachineEvent{start}, m.Events...)
					if tc.name == "truncated history" || tc.name == "already recovered" {
						m.Events = m.Events[:2]
					}
					if tc.second != nil && elapsed >= 11*time.Second {
						second := &fly.MachineRequest{RestartCount: 1, MonitorEvent: &fly.MachineMonitorEvent{ExitEvent: tc.second}}
						if tc.second.Restarting {
							second.RestartCount++
						}
						if tc.name == "first exit truncated" {
							m.Events = m.Events[:1]
						}
						m.State = fly.MachineStateStopped
						m.Events = append([]*fly.MachineEvent{{ID: "second", Type: "exit", Status: "stopped", Timestamp: launch.Add(11 * time.Second).UnixMilli(), Request: second}}, m.Events...)
					}

					return &m, nil
				}}
				lm := newTestLeasableMachine(client, &target)
				lm.retryDelay = func(time.Duration) time.Duration { return time.Second }
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.name == "canceled" {
					time.AfterFunc(11*time.Second, cancel)
				}
				err := lm.waitForSmokeChecks(ctx)
				if tc.wantErr != "" {
					assert.ErrorContains(t, err, tc.wantErr)
				} else {
					assert.NoError(t, err)
				}
				assert.Equal(t, tc.wantWait, time.Since(begin))
			})
		})
	}
}

// The API returns only five events. A retry can have a different slice
// of the same Machine's history on each read.
func TestSmokeCheckTerminalHistory(t *testing.T) {
	type events = []*fly.MachineEvent
	first := &fly.MachineEvent{ID: "a", Type: "exit", Timestamp: 10, Request: &fly.MachineRequest{
		RestartCount: 1, ExitEvent: &fly.MachineExitEvent{ExitCode: 1, Restarting: true},
	}}
	launch := &fly.MachineEvent{Type: "launch", Timestamp: 15}
	stop := &fly.MachineEvent{Type: "exit", Timestamp: 17, Request: &fly.MachineRequest{
		ExitEvent: &fly.MachineExitEvent{ExitCode: 1, Restarting: true, RequestedStop: true},
	}}
	clean := &fly.MachineEvent{Type: "exit", Timestamp: 18, Request: &fly.MachineRequest{ExitEvent: &fly.MachineExitEvent{}}}
	start := &fly.MachineEvent{Type: "start", Timestamp: 20}
	last := &fly.MachineEvent{ID: "b", Type: "exit", Timestamp: 30, Request: &fly.MachineRequest{
		RestartCount: 1, MonitorEvent: &fly.MachineMonitorEvent{ExitEvent: &fly.MachineExitEvent{ExitCode: 1}},
	}}
	multiple := &fly.MachineEvent{ID: "c", Type: "exit", Timestamp: 30, Request: &fly.MachineRequest{
		RestartCount: 2, ExitEvent: &fly.MachineExitEvent{ExitCode: 1},
	}}
	tag := &fly.MachineEvent{Type: "metadata_update", Status: "stopped", Timestamp: 31}
	newStart := &fly.MachineEvent{Type: "start", Timestamp: 40}
	duplicate := *first
	duplicate.ID = last.ID
	for _, tc := range []struct {
		name                  string
		target, poll, current events
		fail                  bool
	}{
		{"both crashes", nil, nil, events{last, start, first}, true},
		{"both already in target", events{last, start, first}, nil, events{last, start, first}, true},
		{"multiple retries", nil, nil, events{multiple}, true},
		{"restart only in target", events{start, first}, nil, events{last}, true},
		{"restart only in poll", nil, events{first}, events{last}, true},
		{"later poll has both exits", nil, events{last}, events{last, start, first}, true},
		{"same terminal in both", events{last, start, first}, nil, events{last}, true},
		{"metadata after exit", events{start, first}, nil, events{tag, last}, true},
		{"missing first exit", nil, nil, events{last, start}, false},
		{"same ID twice", nil, nil, events{last, start, &duplicate}, false},
		{"new launch in target", events{start, launch, first}, nil, events{last}, false},
		{"new launch in current", nil, events{first}, events{last, start, launch, first}, false},
		{"new launch in poll", events{first}, events{launch}, events{last}, false},
		{"stop in target", events{stop, first}, nil, events{last}, false},
		{"stop in current", events{first}, nil, events{multiple, stop}, false},
		{"stop in poll", events{first}, events{stop}, events{last}, false},
		{"stop fell out after terminal", events{first}, events{last, start, stop}, events{tag, last}, false},
		{"launch fell out after terminal", events{first}, events{last, start, launch}, events{tag, last}, false},
		{"clean exit in poll", events{first}, events{clean}, events{last}, false},
		{"requested restart", nil, nil, events{last, start, stop}, false},
		{"stale after start", events{newStart, last, first}, nil, events{last, first}, false},
		{"later start in poll", events{first}, events{newStart}, events{multiple}, false},
		{"recovered", nil, nil, events{newStart, multiple}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := &fly.Machine{ID: "m1", Version: "v1", State: fly.MachineStateStopped, Events: tc.target}
			var history smokeHistory
			if tc.poll != nil {
				_, err := history.checkExit(target, &fly.Machine{ID: "m1", Version: "v1", State: fly.MachineStateStopped, Events: tc.poll})
				assert.NoError(t, err)
			}
			current := &fly.Machine{ID: "m1", Version: "v1", State: fly.MachineStateStopped, Events: tc.current}
			_, err := history.checkExit(target, current)
			if tc.fail {
				assert.ErrorContains(t, err, "appears to be crashing")
			} else {
				assert.NoError(t, err)
				// A second read must not forget a stop or launch from a prior poll.
				_, err = history.checkExit(target, current)
				assert.NoError(t, err)
			}
		})
	}
}

func TestSmokeCheckRestartPolicy(t *testing.T) {
	target := &fly.Machine{ID: "m1", Version: "v1"}
	current := &fly.Machine{ID: "m1", Version: "v1", State: fly.MachineStateStopped, Events: []*fly.MachineEvent{{
		Type: "exit", Timestamp: 30, Request: &fly.MachineRequest{
			RestartCount: 2, ExitEvent: &fly.MachineExitEvent{ExitCode: 1},
		},
	}}}
	for _, policy := range []fly.MachineRestartPolicy{fly.MachineRestartPolicyAlways, fly.MachineRestartPolicyNo, fly.MachineRestartPolicyOnFailure} {
		current.Config = &fly.MachineConfig{Restart: &fly.MachineRestart{Policy: policy}}
		var history smokeHistory
		_, err := history.checkExit(target, current)
		if policy == fly.MachineRestartPolicyOnFailure {
			assert.ErrorContains(t, err, "appears to be crashing")
		} else {
			assert.NoError(t, err)
		}
	}
}

func TestSmokeCheckRetryTarget(t *testing.T) {
	target := &fly.Machine{ID: "m1", Version: "v1", Events: []*fly.MachineEvent{{
		Type: "exit", Timestamp: time.Now().Add(-time.Second).UnixMilli(), Request: &fly.MachineRequest{
			RestartCount: 1, ExitEvent: &fly.MachineExitEvent{ExitCode: 1, Restarting: true},
		},
	}}}
	current := &fly.Machine{ID: "m1", Version: "v1", State: fly.MachineStateStarted}
	var history smokeHistory
	restart, err := history.checkExit(target, current)
	assert.NoError(t, err)
	assert.Same(t, target.Events[0], restart)
	target.Events[0].Timestamp = time.Now().Add(-time.Minute).UnixMilli()
	restart, err = history.checkExit(target, current)
	assert.NoError(t, err)
	assert.Nil(t, restart)
}

func TestSmokeCheckLateLookupMiss(t *testing.T) {
	for _, tc := range []struct {
		name, wantErr string
		wantReads     int
	}{
		{"running", "", 3},
		{"instance ID only", "", 3},
		{"missing", "machine not found", 3},
		{"denied", "forbidden", 3},
		{"superseded", "could not confirm", 3},
		{"failed", "could not confirm", 3},
		{"missing host status", "could not confirm", 3},
		{"wrong ID", "could not confirm", 3},
		{"missing version", "could not confirm", 3},
		{"crashing", "appears to be crashing", 3},
		{"monitor exit", "appears to be crashing", 3},
		{"incomplete exit", "incomplete exit", 3},
		{"timeout", "deadline exceeded", 3},
		{"canceled", "context canceled", 3},
		{"app missing", "app not found", 2},
		{"no prior start", "machine not found", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := fly.Machine{ID: "m1", Version: "v1", State: fly.MachineStateStarted, HostStatus: fly.HostStatusOk}
			wait, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			deadline, _ := wait.Deadline()
			reads := 0
			client := &mock.FlapsClient{GetFunc: func(ctx context.Context, app, id string) (*fly.Machine, error) {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				assert.Equal(t, "test-app", app)
				assert.Equal(t, target.ID, id)
				reads++
				current := target
				switch reads {
				case 1:
					if tc.name == "no prior start" {
						current.State = "starting"
					}

					return &current, nil
				case 2:
					if tc.name == "app missing" {
						return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusNotFound, OriginalError: errors.New("app not found")}
					}

					return nil, notFoundErr()
				case 3:
					// The confirmation is the last live smoke read.
				default:
					return nil, errors.New("unexpected extra poll")
				}

				switch tc.name {
				case "missing":
					return nil, notFoundErr()
				case "denied":
					return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusForbidden, OriginalError: errors.New("forbidden")}
				case "superseded":
					current.Version = "v2"
				case "missing version":
					current.Version = ""
				case "instance ID only":
					current.Version, current.InstanceID = "", "v1"
				case "missing host status":
					current.HostStatus = ""
				case "wrong ID":
					current.ID = "other"
				case "failed":
					current.State = "failed"
				case "incomplete exit":
					current.Events = []*fly.MachineEvent{{Type: "exit"}}
				case "crashing", "monitor exit":
					req := &fly.MachineRequest{RestartCount: 2, ExitEvent: &fly.MachineExitEvent{Restarting: true, ExitCode: 1}}
					if tc.name == "monitor exit" {
						req.MonitorEvent = &fly.MachineMonitorEvent{ExitEvent: req.ExitEvent}
						req.ExitEvent = nil
					}
					current.Events = append([]*fly.MachineEvent{{Type: "exit", Request: req}}, startedMachine(id).Events...)
				case "timeout":
					<-ctx.Done() // Even a successful response is too late.
				case "canceled":
					time.AfterFunc(10*time.Millisecond, cancel)
				}

				return &current, nil
			}}
			lm := newTestLeasableMachine(client, &target)
			lm.retryDelay = func(time.Duration) time.Duration {
				if reads == 2 {
					return time.Second // Backoff exceeds the remaining time. Later jitter could be shorter.
				}
				return 0
			}
			err := lm.WaitForSmokeChecksToPass(wait)
			assert.Equal(t, tc.wantReads, reads)
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
			} else {
				assert.NoError(t, err)
				assert.False(t, time.Now().Before(deadline))
			}
		})
	}
}

// TestWaitForSmokeChecksToPass_PersistentNotFoundFails verifies that a machine
// that never shows up within the smoke check window is reported as an error
// rather than treated as healthy.
func TestWaitForSmokeChecksToPass_PersistentNotFoundFails(t *testing.T) {
	calls := atomic.Int32{}
	client := &mock.FlapsClient{
		GetFunc: func(ctx context.Context, appName, machineID string) (*fly.Machine, error) {
			calls.Add(1)
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, notFoundErr()
		},
	}

	lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})

	// Shorten the 10s smoke check window.
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	err := lm.WaitForSmokeChecksToPass(ctx)
	assert.True(t, isNotFoundErr(err), "error should be a not found error")
	assert.Greater(t, calls.Load(), int32(1), "404s must be retried before giving up")
}

// TestWaitForSmokeChecksToPass_NotFoundThenTransientFails verifies that a
// transient error doesn't erase an earlier 404: the machine was never
// observed, so smoke checks must not pass.
func TestWaitForSmokeChecksToPass_NotFoundThenTransientFails(t *testing.T) {
	calls := atomic.Int32{}
	client := &mock.FlapsClient{
		GetFunc: func(ctx context.Context, appName, machineID string) (*fly.Machine, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if calls.Add(1) == 1 {
				return nil, notFoundErr()
			}

			return nil, &flaps.FlapsError{
				OriginalError:      fmt.Errorf("unavailable"),
				ResponseStatusCode: http.StatusServiceUnavailable,
				ResponseBody:       []byte("unavailable"),
			}
		},
	}

	lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})

	// Shorten the 10s smoke check window.
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	err := lm.WaitForSmokeChecksToPass(ctx)
	assert.True(t, isNotFoundErr(err), "a transient error must not erase an earlier 404")
	assert.Greater(t, calls.Load(), int32(1), "transient errors must be retried")
}

// TestWaitForSmokeChecksToPass_NotFoundThenFoundPassesAtDeadline verifies that
// once the machine has been found, an earlier 404 doesn't fail smoke checks
// when the window elapses before the machine has been up long enough.
func TestWaitForSmokeChecksToPass_NotFoundThenFoundPassesAtDeadline(t *testing.T) {
	calls := atomic.Int32{}
	client := &mock.FlapsClient{
		GetFunc: func(ctx context.Context, appName, machineID string) (*fly.Machine, error) {
			if calls.Add(1) == 1 {
				return nil, notFoundErr()
			}

			// Found, but without a start event, so smoke checks keep polling
			// until the window elapses.
			return &fly.Machine{ID: machineID}, nil
		},
	}

	lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})

	// Shorten the 10s smoke check window.
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	err := lm.WaitForSmokeChecksToPass(ctx)
	assert.NoError(t, err, "a 404 followed by a successful Get must not fail smoke checks")
	assert.Greater(t, calls.Load(), int32(1))
}

// TestSmokeCheckStopsReadingAfterWindow verifies that smoke checks don't ask for
// the machine again once the window has closed or the deploy is canceled.
func TestSmokeCheckStopsReadingAfterWindow(t *testing.T) {
	for _, tc := range []struct {
		name      string
		getErr    error
		cancelAt  time.Duration
		wantErr   string
		wantWait  time.Duration
		wantReads int
	}{
		{name: "passes", wantWait: smokeWindow, wantReads: 4},
		{name: "never found", getErr: notFoundErr(), wantErr: "machine not found", wantWait: smokeWindow, wantReads: 4},
		{name: "canceled", cancelAt: 4 * time.Second, wantErr: "context canceled", wantWait: 4 * time.Second, wantReads: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				begin := time.Now()
				reads := 0
				client := &mock.FlapsClient{GetFunc: func(ctx context.Context, _, id string) (*fly.Machine, error) {
					reads++
					assert.NoError(t, ctx.Err(), "read sent after the smoke check window")
					if tc.getErr != nil {
						return nil, tc.getErr
					}

					return &fly.Machine{ID: id, State: fly.MachineStateStarted, Events: []*fly.MachineEvent{
						{Type: "start", Timestamp: begin.UnixMilli()},
						{Type: "launch", Timestamp: begin.Add(-time.Second).UnixMilli()},
					}}, nil
				}}
				lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
				// Reads at 0, 3, 6 and 9 seconds, so the window closes during a delay.
				lm.retryDelay = func(time.Duration) time.Duration { return 3 * time.Second }
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancelAt > 0 {
					time.AfterFunc(tc.cancelAt, cancel)
				}

				err := lm.waitForSmokeChecks(ctx)
				if tc.wantErr != "" {
					assert.ErrorContains(t, err, tc.wantErr)
				} else {
					assert.NoError(t, err)
				}
				assert.Equal(t, tc.wantWait, time.Since(begin))
				assert.Equal(t, tc.wantReads, reads)
			})
		})
	}
}

// TestSmokeCheckWindowClosesBeforeRecheck verifies that the recheck after a
// late 404 isn't sent, and smoke checks fail, if the window has closed by then.
func TestSmokeCheckWindowClosesBeforeRecheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		begin := time.Now()
		target := fly.Machine{ID: "m1", Version: "v1", State: fly.MachineStateStarted, HostStatus: fly.HostStatusOk}
		reads := 0
		var window context.Context
		client := &mock.FlapsClient{GetFunc: func(ctx context.Context, _, _ string) (*fly.Machine, error) {
			reads++
			window = ctx
			if reads == 1 {
				current := target

				return &current, nil
			}

			return nil, notFoundErr()
		}}
		lm := newTestLeasableMachine(client, &target)
		lm.retryDelay = func(time.Duration) time.Duration {
			if reads == 2 {
				<-window.Done()
			}

			return time.Second
		}

		err := lm.waitForSmokeChecks(t.Context())
		assert.ErrorContains(t, err, "rechecking machine m1")
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, smokeWindow, time.Since(begin))
		assert.Equal(t, 2, reads)
	})
}

// TestReleaseLease_CanceledContext verifies that a lease is still released
// when the caller's context was already canceled, e.g. by Ctrl-C.
func TestReleaseLease_CanceledContext(t *testing.T) {
	var releasedWithLiveCtx atomic.Bool
	client := &mock.FlapsClient{
		ReleaseLeaseFunc: func(ctx context.Context, appName, machineID, nonce string) error {
			assert.Equal(t, "test-nonce", nonce)
			if ctx.Err() == nil {
				releasedWithLiveCtx.Store(true)
			}
			return ctx.Err()
		},
	}
	lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
	lm.leaseNonce = "test-nonce"

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	assert.NoError(t, lm.ReleaseLease(ctx))
	assert.True(t, releasedWithLiveCtx.Load(), "lease should be released with a context that isn't canceled")
}

func TestReleaseExitEventAfterStalledRead(t *testing.T) {
	defer func(d time.Duration) { exitEventReadTimeout = d }(exitEventReadTimeout)
	exitEventReadTimeout = 50 * time.Millisecond

	calls := 0
	exit := &fly.MachineEvent{Type: "exit"}
	client := &mock.FlapsClient{GetFunc: func(ctx context.Context, _, _ string) (*fly.Machine, error) {
		calls++
		if calls == 1 {
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
				t.Error("exit-event read was not bounded")
			}

			// The real flaps client reports a timed-out read as a canceled
			// request that does not wrap context.DeadlineExceeded.
			return nil, fmt.Errorf("failed to get VM m1: %w", errors.New("net/http: request canceled"))
		}

		return &fly.Machine{Events: []*fly.MachineEvent{exit, {Type: "start"}}}, nil
	}}
	lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
	ctx, done := statuslogger.SingleLine(iostreams.NewContext(t.Context(), lm.io), false)
	defer done(false)
	event, err := lm.WaitForEventTypeAfterType(ctx, "exit", "start", 5*time.Minute, true)
	assert.NoError(t, err)
	assert.Same(t, exit, event)
	assert.Equal(t, 2, calls)
}

func TestWaitForStateBoundsEachRead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		want    time.Duration
	}{
		{"long wait", 5 * time.Minute, 70 * time.Second},
		{"short wait", 5 * time.Second, 5 * time.Second},
		{"unlimited wait", 0, 70 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			earliest := time.Now().Add(tc.want)
			var firstDeadline time.Time
			calls := 0
			client := &mock.FlapsClient{WaitFunc: func(ctx context.Context, app, id string, opts ...flaps.WaitOption) error {
				calls++
				deadline, ok := ctx.Deadline()
				if !ok {
					t.Fatal("state read has no deadline")
				}
				if deadline.Before(earliest) || deadline.After(time.Now().Add(tc.want)) {
					t.Fatalf("deadline %v outside expected bounds for %v", deadline, tc.want)
				}
				if calls == 1 {
					firstDeadline = deadline
					if tc.timeout != tc.want {
						earliest = time.Now().Add(tc.want)
					}

					return context.DeadlineExceeded
				}
				if tc.timeout == tc.want && !deadline.Equal(firstDeadline) {
					t.Fatalf("retry extended caller deadline from %v to %v", firstDeadline, deadline)
				}

				return nil
			}}
			lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
			assert.NoError(t, lm.WaitForState(t.Context(), "stopped", tc.timeout, WithAllowInfinite(true)))
			assert.Equal(t, 2, calls)
		})
	}
}

func TestWaitForHealthchecksToPass_RecoversReadAddressLoss(t *testing.T) {
	calls := atomic.Int32{}
	client := &mock.FlapsClient{
		GetFunc: func(ctx context.Context, appName, machineID string) (*fly.Machine, error) {
			n := calls.Add(1)
			if n == 1 {
				return nil, &net.OpError{Op: "read", Net: "tcp", Err: syscall.EADDRNOTAVAIL}
			}

			return &fly.Machine{
				ID:    machineID,
				State: fly.MachineStateStarted,
				Checks: []*fly.MachineCheckStatus{
					{Name: "alive", Status: fly.Passing},
				},
			}, nil
		},
	}

	lm := newTestLeasableMachine(client, &fly.Machine{
		ID: "m1",
		Config: &fly.MachineConfig{
			Checks: map[string]fly.MachineCheck{"alive": {}},
		},
	})

	err := lm.WaitForHealthchecksToPass(context.Background(), 10*time.Second)
	assert.NoError(t, err, "transient Get errors during health polling must not abort the wait")
	assert.Equal(t, int32(2), calls.Load())
}

func TestWaitForHealthchecksToPass_PersistentReadAddressLoss(t *testing.T) {
	activeReads := 0
	client := &mock.FlapsClient{GetFunc: func(ctx context.Context, app, id string) (*fly.Machine, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		activeReads++
		return nil, &net.OpError{Op: "read", Net: "tcp", Err: syscall.EADDRNOTAVAIL}
	}}
	lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1", Config: &fly.MachineConfig{
		Checks: map[string]fly.MachineCheck{"alive": {}},
	}})
	start := time.Now()
	err := lm.WaitForHealthchecksToPass(t.Context(), 500*time.Millisecond)
	elapsed := time.Since(start)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.GreaterOrEqual(t, activeReads, 2)
	assert.Less(t, elapsed, time.Second)
	t.Logf("active GETs=%d elapsed=%v", activeReads, elapsed)
}

func TestWaitForHealthchecksToPass_HealthReads(t *testing.T) {
	type read struct {
		machine *fly.Machine
		err     error
	}
	passing := func(id, version, state string) read {
		return read{machine: &fly.Machine{
			ID: id, Version: version, State: state,
			Checks: []*fly.MachineCheckStatus{{Name: "alive", Status: fly.Passing}},
		}}
	}
	missing := read{err: fmt.Errorf("failed to get VM m1: %w", notFoundErr())}
	appMissing := read{err: &flaps.FlapsError{ResponseStatusCode: http.StatusNotFound, OriginalError: errors.New("app not found")}}
	pending := read{machine: &fly.Machine{ID: "m1", Version: "v1", State: fly.MachineStateStarted}}
	other := passing("m1", "v2", fly.MachineStateStarted)
	legacy := passing("m1", "", fly.MachineStateStarted)
	legacy.machine.InstanceID = "v1"
	replacedLegacy := passing("m1", "", fly.MachineStateStarted)
	replacedLegacy.machine.InstanceID = "v2"
	mixed := passing("m1", "v1", fly.MachineStateStarted)
	mixed.machine.Checks = append(mixed.machine.Checks, &fly.MachineCheckStatus{Name: "ready", Status: fly.Critical})
	both := passing("m1", "v1", fly.MachineStateStarted)
	both.machine.Checks = append(both.machine.Checks, &fly.MachineCheckStatus{Name: "ready", Status: fly.Passing})
	healthy := passing("m1", "v1", fly.MachineStateStarted)
	target := &fly.Machine{ID: "m1", Version: "v1"}
	oldTarget := &fly.Machine{ID: "m1", InstanceID: "v1"}
	twoChecks := &fly.Machine{ID: "m1", Version: "v1", Config: &fly.MachineConfig{
		Checks: map[string]fly.MachineCheck{"alive": {}, "ready": {}},
	}}
	for _, tc := range []struct {
		name    string
		target  *fly.Machine
		reads   []read
		wantErr string
	}{
		{"first poll", target, []read{missing, healthy}, ""},
		{"checks pending", target, []read{pending, missing, pending, healthy}, ""},
		{"still missing", target, []read{missing, missing}, "machine not found"},
		{"second miss after pending", target, []read{missing, pending, missing}, "machine not found"},
		{"app missing", target, []read{appMissing}, "app not found"},
		{"untyped", target, []read{{err: errors.New("machine not found")}}, "machine not found"},
		{"replaced on first read", target, []read{other}, "cannot verify health"},
		{"stopped on first read", target, []read{passing("m1", "v1", fly.MachineStateStopped)}, "cannot verify health"},
		{"starting", target, []read{passing("m1", "v1", "starting"), healthy}, ""},
		{"instance id target", oldTarget, []read{missing, healthy}, ""},
		{"instance id target changed", oldTarget, []read{missing, replacedLegacy}, "cannot verify health"},
		{"no version to recheck", &fly.Machine{ID: "m1"}, []read{missing}, "machine not found"},
		{"instance id response", target, []read{missing, legacy}, ""},
		{"missing check", twoChecks, []read{mixed, healthy, both}, ""},
		{"missing check after miss", twoChecks, []read{mixed, missing, healthy, both}, ""},
		{"replaced after miss", target, []read{missing, pending, other}, "cannot verify health"},
		{"wrong machine", target, []read{missing, passing("m2", "v1", fly.MachineStateStarted)}, "cannot verify health"},
		{"failed", target, []read{missing, passing("m1", "v1", "failed")}, "cannot verify health"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := &mock.FlapsClient{GetFunc: func(ctx context.Context, app, id string) (*fly.Machine, error) {
				assert.Equal(t, "test-app", app)
				assert.Equal(t, "m1", id)
				if calls >= len(tc.reads) {
					t.Fatal("unexpected extra health read")
				}
				r := tc.reads[calls]
				calls++

				return r.machine, r.err
			}}
			m := *tc.target
			if m.Config == nil {
				m.Config = &fly.MachineConfig{Checks: map[string]fly.MachineCheck{"alive": {}}}
			}
			lm := newTestLeasableMachine(client, &m)
			err := lm.WaitForHealthchecksToPass(t.Context(), time.Second)
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, len(tc.reads), calls)
		})
	}
}

// Ensure a smoke window cannot pass without reading the deployed Machine,
// even if its first status request takes the entire window.
func TestSmokeObservationDeadline(t *testing.T) {
	for _, tc := range []struct {
		name    string
		recover bool
		version string
		wantErr bool
	}{
		{"unreadable", false, "", true},
		{"recovered", true, "current", false},
		{"different version", true, "other", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				start := time.Now()
				client := &mock.FlapsClient{GetFunc: func(ctx context.Context, _, id string) (*fly.Machine, error) {
					if calls.Add(1) == 1 || !tc.recover {
						<-ctx.Done()
						return nil, ctx.Err()
					}
					m := startedMachine(id)
					m.State = fly.MachineStateStarted
					m.HostStatus = fly.HostStatusOk
					m.Version = tc.version

					return m, nil
				}}
				lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1", Version: "current"})
				lm.retryDelay = func(time.Duration) time.Duration { return time.Second }
				err := lm.waitForSmokeChecks(t.Context())
				if tc.wantErr {
					assert.ErrorContains(t, err, "could not observe")
				} else {
					assert.NoError(t, err)
				}
				assert.LessOrEqual(t, time.Since(start), smokeWindow)
				if tc.name != "different version" {
					assert.Equal(t, int32(2), calls.Load())
				}
			})
		})
	}
}

// Ensure three healthy Machines cannot hide a fourth that crashes after
// a stalled read recovers. The original pool remains unusable throughout.
func TestSmokeCrashAfterRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		begin := time.Now()
		results := make(chan error, 4)
		for _, id := range []string{"a", "b", "c", "d"} {
			go func() {
				client := &mock.FlapsClient{GetFunc: func(ctx context.Context, _, id string) (*fly.Machine, error) {
					m := startedMachine(id)
					m.State, m.HostStatus, m.Version = fly.MachineStateStarted, fly.HostStatusOk, "v1"
					if id != "d" {
						return m, nil
					}
					if !flapsutil.IsFreshRead(ctx) {
						<-ctx.Done()
						return nil, ctx.Err()
					}
					m.Events[0].Timestamp = time.Now().UnixMilli()
					if time.Since(begin) >= 6*time.Second {
						req := &fly.MachineRequest{RestartCount: 2, ExitEvent: &fly.MachineExitEvent{ExitCode: 1, Restarting: true}}
						m.Events = append([]*fly.MachineEvent{{Type: "exit", Timestamp: time.Now().UnixMilli(), Request: req}}, m.Events...)
					}

					return m, nil
				}}
				lm := newTestLeasableMachine(client, &fly.Machine{ID: id, Version: "v1"})
				lm.retryDelay = func(time.Duration) time.Duration { return time.Second }
				results <- lm.waitForSmokeChecks(t.Context())
			}()
		}
		failures := 0
		for range 4 {
			if err := <-results; err != nil {
				failures++
				assert.ErrorContains(t, err, "appears to be crashing")
			}
		}
		assert.Equal(t, 1, failures)
	})
}

// Ensure a normal server timeout following a local stall does not send
// the next long poll back to the original connection.
func TestWaitRecoveryAfterServerTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		client := &mock.FlapsClient{WaitFunc: func(ctx context.Context, _, _ string, _ ...flaps.WaitOption) error {
			calls++
			switch calls {
			case 1:
				<-ctx.Done()
				return ctx.Err()
			case 2:
				assert.True(t, flapsutil.IsFreshRead(ctx))
				return context.DeadlineExceeded
			default:
				assert.True(t, flapsutil.IsFreshRead(ctx))
				return nil
			}
		}}
		var poll stateWait
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		assert.ErrorIs(t, poll.once(ctx, client, "app", "m1"), context.DeadlineExceeded)
		assert.ErrorIs(t, poll.once(ctx, client, "app", "m1"), context.DeadlineExceeded)
		assert.NoError(t, poll.once(ctx, client, "app", "m1"))
		assert.Equal(t, 3, calls)
	})
}

// Ensure a slow but valid first response can still win, and a quick
// transient error does not use up recovery for a later stalled read.
func TestSmokeSlowStatus(t *testing.T) {
	for _, tc := range []string{"slow success", "slow success with failed recovery", "recovery dial failed", "transient then stall", "empty response"} {
		t.Run(tc, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				client := &mock.FlapsClient{GetFunc: func(ctx context.Context, _, id string) (*fly.Machine, error) {
					n := calls.Add(1)
					switch tc {
					case "slow success", "slow success with failed recovery", "recovery dial failed":
						if tc == "recovery dial failed" && flapsutil.IsFreshRead(ctx) {
							return nil, &net.OpError{Op: "dial", Err: errors.New("no route to host")}
						}
						if tc == "slow success with failed recovery" && flapsutil.IsFreshRead(ctx) {
							return nil, &flaps.FlapsError{ResponseStatusCode: 503}
						}
						select {
						case <-time.After(7 * time.Second):
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					case "transient then stall":
						if n == 1 {
							return nil, &flaps.FlapsError{ResponseStatusCode: 503}
						}
						if !flapsutil.IsFreshRead(ctx) {
							<-ctx.Done()
							return nil, ctx.Err()
						}
					case "empty response":
						return nil, nil
					}

					return startedMachine(id), nil
				}}
				lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
				lm.retryDelay = func(time.Duration) time.Duration { return time.Second }
				begin := time.Now()
				err := lm.waitForSmokeChecks(t.Context())
				if tc == "empty response" {
					assert.ErrorContains(t, err, "incomplete machine")
					return
				}
				assert.NoError(t, err)
				assert.Less(t, time.Since(begin), smokeWindow)
			})
		})
	}
}

// Ensure a fast recovery error is handled while there is still time to
// retry. A late 404 must not be erased by an earlier healthy observation.
func TestSmokeRecoveryErrors(t *testing.T) {
	for _, missing := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			var pooled, fresh atomic.Int32
			client := &mock.FlapsClient{GetFunc: func(ctx context.Context, _, id string) (*fly.Machine, error) {
				if flapsutil.IsFreshRead(ctx) {
					n := fresh.Add(1)
					if missing {
						return nil, notFoundErr()
					}
					if n == 1 {
						return nil, &flaps.FlapsError{ResponseStatusCode: 503}
					}

					return startedMachine(id), nil
				}
				if pooled.Add(1) == 1 && missing {
					return &fly.Machine{ID: id}, nil
				}
				<-ctx.Done()

				return nil, ctx.Err()
			}}
			lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
			lm.retryDelay = func(time.Duration) time.Duration { return time.Second }
			err := lm.waitForSmokeChecks(t.Context())
			if missing {
				assert.ErrorContains(t, err, "machine not found")
			} else {
				assert.NoError(t, err)
			}
			assert.GreaterOrEqual(t, fresh.Load(), int32(2))
		})
	}
}

// Ensure a recovery 404 after a confirmed start gets the reserved final
// check even if waiting for the next retry would exhaust the window.
func TestSmokeLateRecoveryMiss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		target := fly.Machine{ID: "m1", Version: "v1", State: fly.MachineStateStarted, HostStatus: fly.HostStatusOk}
		var pooled, fresh atomic.Int32
		client := &mock.FlapsClient{GetFunc: func(ctx context.Context, _, id string) (*fly.Machine, error) {
			if flapsutil.IsFreshRead(ctx) {
				if fresh.Add(1) == 1 {
					return nil, notFoundErr()
				}
				return &target, nil
			}
			if pooled.Add(1) == 1 {
				return &target, nil
			}
			<-ctx.Done()

			return nil, ctx.Err()
		}}
		lm := newTestLeasableMachine(client, &target)
		lm.retryDelay = func(time.Duration) time.Duration { return 8 * time.Second }
		assert.NoError(t, lm.waitForSmokeChecks(t.Context()))
		assert.Equal(t, int32(2), fresh.Load())
	})
}

// Ensure a failed recovery connection cannot displace a working pool or
// hide a retryable server response, regardless of which reply arrives first.
func TestSmokeKeepsWorkingPool(t *testing.T) {
	for _, tc := range []struct {
		name        string
		failFirst   bool
		pooledDelay time.Duration
	}{
		{"slow success", false, 7 * time.Second},
		{"server error first", true, 5100 * time.Millisecond},
		{"dial error first", true, 5500 * time.Millisecond},
		{"transient dial first", true, 5500 * time.Millisecond},
		{"silent recovery connection", true, 5100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var pooled atomic.Int32
				client := &mock.FlapsClient{GetFunc: func(ctx context.Context, _, id string) (*fly.Machine, error) {
					if flapsutil.IsFreshRead(ctx) {
						if tc.name == "silent recovery connection" {
							<-ctx.Done()
							return nil, ctx.Err()
						}
						time.Sleep(200 * time.Millisecond)
						if tc.name == "transient dial first" {
							return nil, &net.OpError{Op: "dial", Err: errors.New("connection refused")}
						}

						return nil, &net.OpError{Op: "dial", Err: errors.New("no route to host")}
					}
					if pooled.Add(1) == 1 {
						time.Sleep(tc.pooledDelay)
						if tc.failFirst {
							return nil, &flaps.FlapsError{ResponseStatusCode: 503}
						}
						return &fly.Machine{ID: id}, nil
					}

					return startedMachine(id), nil
				}}
				lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1"})
				lm.retryDelay = func(time.Duration) time.Duration { return time.Second }
				assert.NoError(t, lm.waitForSmokeChecks(t.Context()))
				assert.Equal(t, int32(2), pooled.Load())
			})
		})
	}
}
