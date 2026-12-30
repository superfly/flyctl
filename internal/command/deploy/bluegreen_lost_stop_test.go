package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/mock"
	"golang.org/x/net/http2"
)

// Only the affected Machine goes through the real stop transport.
type lostStopClient struct {
	*mockFlapsClient
	app   *flaps.App
	api   *flaps.Client
	lease *fly.MachineLease
}

func (c *lostStopClient) FindLease(context.Context, string, string) (*fly.MachineLease, error) {
	return c.lease, nil
}

func (c *lostStopClient) Stop(ctx context.Context, app string, in fly.StopMachineInput, nonce string) error {
	if in.ID == "1" {
		if c.lease.Data.Nonce == "" {
			c.lease.Data.Nonce = nonce
		}
		return c.api.Stop(ctx, c.app.Name, in, nonce)
	}

	return c.mockFlapsClient.Stop(ctx, app, in, nonce)
}

func TestBlueGreenLostStop(t *testing.T) {
	for _, scenario := range []string{
		"started", "stopped", "stopping", "replaced", "restarted", "missing history",
		"delayed stop", "started with stop event", "started after stop", "started after exit", "started after crash", "started between stops",
		"stop marked started", "exit marked started", "stop after exit",
		"late restart", "host unavailable", "sibling wait failed", "destroy refused", "sibling destroy failed",
		"both deletes failed", "instance only", "legacy read", "version only", "no version", "conflicting version", "legacy lease mismatch",
		"queued replacement", "lease lost", "lease expires", "natural exit", "crash",
		"restart after stop", "monitor restart after stop", "late restart flag",
		"requested exit", "requested monitor exit", "requested crash", "requested restart", "requested during restart",
		"conflicting exit payloads", "requested after replacement", "stale requested exit", "requested before crash", "requested after restart",
		"abort", "cancel", "deadline", "final deadline", "restart pending", "restart stopping",
	} {
		t.Run(scenario, func(t *testing.T) {
			c := &lostStopClient{mockFlapsClient: &mockFlapsClient{nextMachineID: 2, leases: map[string]struct{}{"3": {}, "4": {}}}}
			bg := newBlueGreenStrategy(c, 2)
			bg.timeout = 5 * time.Minute
			if scenario == "stopping" {
				// A sibling's long shutdown must not extend lost-stop cleanup.
				bg.defaultWait = true
				bg.blueMachines[1].leasableMachine.Machine().Config = &fly.MachineConfig{
					StopConfig: &fly.StopConfig{Timeout: fly.MustParseDuration("5m")},
				}
			}
			// A network substring in the URL must not trigger another POST.
			if scenario == "stopped" {
				bg.app.Name = "geofly"
			}
			c.app = bg.app
			bg.appConfig.AppName = bg.app.Name
			var out blueGreenOutputBuffer
			bg.io.ErrOut = &out
			blue := bg.blueMachines[0].leasableMachine
			m := blue.Machine()
			m.State, m.Version, m.InstanceID = "started", "v1", "v1"
			m.Events = []*fly.MachineEvent{{ID: "first", Type: "start", Status: "started"}}
			switch scenario {
			case "instance only", "legacy lease mismatch":
				m.Version = ""
			case "version only":
				m.InstanceID = ""
			case "restart pending":
				m.State = "stopped"
				m.Events[0] = &fly.MachineEvent{ID: "first", Type: "exit", Status: "stopped", Request: &fly.MachineRequest{ExitEvent: &fly.MachineExitEvent{Restarting: true}}}
			case "restart stopping", "requested during restart":
				m.State = "stopping"
				m.Events[0] = &fly.MachineEvent{ID: "first", Type: "restart", Status: "stopping"}
			}
			require.NoError(t, blue.AcquireLease(t.Context(), time.Hour))
			if scenario == "queued replacement" {
				bg.maxConcurrent = 1
				bg.blueMachines[0], bg.blueMachines[1] = bg.blueMachines[1], bg.blueMachines[0]
				c.destroyFunc = func(id string) error {
					if id == "2" {
						time.Sleep(5 * time.Second)
					}
					return nil
				}
			}
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				bg.aborted = make(chan struct{})
				if scenario == "deadline" || scenario == "final deadline" {
					bg.timeout = 5 * time.Second
				}
				c.lease = &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Version: "v1", ExpiresAt: time.Now().Add(time.Hour).Unix()}}
				if scenario == "legacy lease mismatch" {
					c.lease.Data.Version = "v2"
				}
				if scenario == "lease lost" {
					c.lease.Data.Nonce = "another"
				}
				if scenario == "lease expires" {
					c.lease.Data.ExpiresAt = time.Now().Add(4 * time.Second).Unix()
				}
				var start time.Time
				posts := 0
				api, err := flaps.NewWithOptions(t.Context(), flaps.NewClientOpts{Transport: updateOutcomeRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/machines/1/stop") {
						t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					}
					posts++
					start = time.Now()

					return nil, http2.StreamError{StreamID: 1, Code: http2.ErrCodeInternal, Cause: errors.New("received from peer")}
				})})
				require.NoError(t, err)
				c.api = api
				c.GetFunc = func(ctx context.Context, _, id string) (*fly.Machine, error) {
					if id != m.ID {
						return (&mockFlapsClient{}).Get(ctx, "", id)
					}
					if start.IsZero() {
						return m, nil // pre-stop host refresh
					}
					if !strings.Contains(out.String(), "fly machine status -a "+bg.app.Name+" 1") {
						t.Error("missing inspection guidance before observation")
					}

					return lostStopSnapshot(ctx, scenario, m, time.Since(start), bg.aborted, cancel)
				}
				guardedFailed := scenario == "destroy refused" || scenario == "both deletes failed"
				siblingFailed := scenario == "sibling destroy failed" || scenario == "both deletes failed"
				if guardedFailed || siblingFailed {
					c.destroyFunc = func(id string) error {
						if siblingFailed && id == "2" {
							return errors.New("destroy refused")
						}
						if guardedFailed && id == "1" {
							return &flaps.FlapsError{ResponseStatusCode: 408, OriginalError: errors.New("lost destroy response")}
						}

						return nil
					}
				}
				waits := &mock.FlapsClient{WaitFunc: func(ctx context.Context, _, id string, _ ...flaps.WaitOption) error {
					switch id {
					case "1":
						if scenario == "started" {
							<-ctx.Done()
							return ctx.Err()
						}
					case "2":
						select {
						case <-ctx.Done():
							return ctx.Err()
						case <-time.After(3 * time.Second):
						}
						if scenario == "sibling wait failed" {
							return &flaps.FlapsError{ResponseStatusCode: 400, OriginalError: errors.New("invalid wait")}
						}
					}

					return nil
				}}
				err = bg.Deploy(flapsutil.NewContextWithClient(ctx, waits))
				t.Log(time.Since(start), err)
				require.Equal(t, 1, posts)
				require.Equal(t, []string{"2"}, c.stopped)
				switch scenario {
				case "cancel":
					require.ErrorIs(t, err, context.Canceled)
				case "abort":
					require.ErrorIs(t, err, ErrAborted)
				case "deadline":
					require.ErrorIs(t, err, ErrWaitTimeout)
					require.Equal(t, bg.timeout, time.Since(start))
				case "final deadline":
					require.ErrorIs(t, err, context.DeadlineExceeded)
					require.Equal(t, bg.timeout, time.Since(start))
				default:
					require.GreaterOrEqual(t, time.Since(start), 3*time.Second)
				}
				if err != nil {
					before := out.String()
					require.NoError(t, bg.Rollback(t.Context(), err))
					rollback := strings.TrimPrefix(out.String(), before)
					if siblingFailed {
						require.ErrorContains(t, err, "1 blue machine(s) were not destroyed: 2")
						require.Contains(t, before, formatDestroyCommand(bg.app.Name, []string{"2"}))
					}
					switch scenario {
					case "both deletes failed":
						require.Contains(t, rollback, "fly machine status -a test-app 1")
						require.NotContains(t, rollback, "fly machine status -a test-app 2")
						require.NotContains(t, rollback, "--force")
					case "sibling destroy failed":
						require.Contains(t, rollback, "Failed to destroy blue machines (2)")
						require.Contains(t, rollback, "fly machines destroy --force")
						require.NotContains(t, rollback, "fly machine status")
					default:
						require.NotContains(t, out.String(), "--force")
					}
				}
				var ids []string
				for _, call := range c.destroyCalls {
					ids = append(ids, call.input.ID)
					if call.input.ID == "1" {
						require.False(t, call.input.Kill)
						require.NotEmpty(t, call.nonce)
					}
				}
				switch scenario {
				case "delayed stop", "requested exit", "requested monitor exit", "stopped", "stopping", "destroy refused", "crash", "sibling destroy failed", "both deletes failed", "instance only", "legacy read", "version only":
					if guardedFailed || siblingFailed {
						require.ErrorIs(t, err, ErrDestroyBlueMachines)
						if guardedFailed {
							require.ErrorContains(t, err, "lost destroy response")
						}
					} else {
						require.NoError(t, err)
					}
					require.ElementsMatch(t, []string{"1", "2"}, ids)
					if scenario == "stopping" {
						require.GreaterOrEqual(t, time.Since(start), 71*time.Second)
						require.Equal(t, bg.timeout, bg.stopDeadline.Sub(start))
					}
				default:
					switch scenario {
					case "late restart", "late restart flag", "queued replacement", "lease expires", "lease lost", "final deadline", "legacy lease mismatch":
						require.ErrorIs(t, err, ErrDestroyBlueMachines)
						require.Equal(t, []string{"2"}, ids)
					default:
						require.Empty(t, ids)
						require.ErrorIs(t, err, ErrWaitForStoppedState)
					}
					var reset http2.StreamError
					require.ErrorAs(t, err, &reset)
					require.ErrorContains(t, err, "machine 1")
					require.ErrorContains(t, err, "INTERNAL_ERROR")
					require.Less(t, time.Since(start), 30*time.Second)
				}
			})
		})
	}
}

func lostStopSnapshot(ctx context.Context, scenario string, m *fly.Machine, elapsed time.Duration, aborted chan struct{}, cancel context.CancelFunc) (*fly.Machine, error) {
	current := *m
	current.State = "stopped"
	stop := &fly.MachineEvent{ID: "stop", Type: "stop", Status: "stopping"}
	current.Events = []*fly.MachineEvent{
		{ID: "end", Type: "exit", Status: "stopped"}, stop,
		{ID: "cordon", Type: "cordon", Status: m.State},
		{ID: "tag", Type: "metadata_update", Status: m.State}, m.Events[0],
	}
	switch scenario {
	case "abort", "cancel", "deadline":
		if scenario == "abort" {
			close(aborted)
		}
		if scenario == "cancel" {
			cancel()
		}
		<-ctx.Done()

		return nil, ctx.Err()
	case "final deadline":
		if elapsed >= 3*time.Second {
			<-ctx.Done()
			return nil, ctx.Err()
		}
	case "stop marked started":
		stop.Status = "started"
	case "exit marked started", "stop after exit":
		stop.Status = "stopped"
		current.Events[0], current.Events[1] = stop, current.Events[0]
		if scenario == "exit marked started" {
			current.Events[1].Status = "started"
		}
	case "started", "sibling wait failed":
		return m, nil
	case "delayed stop", "started with stop event", "started after stop", "started after exit", "started after crash", "started between stops":
		// The next read looks stopped. Never discard evidence of an
		// intervening restart just because the version stayed the same.
		if elapsed < time.Second {
			current.State = "started"
			current.Events = current.Events[2:]
			switch scenario {
			case "started with stop event":
				current.Events[0].Type = "stop"
			case "started after stop":
				current.Events[1] = stop
			case "started after exit", "started after crash":
				current.Events[1] = &fly.MachineEvent{ID: "earlier", Type: strings.TrimPrefix(scenario, "started after "), Status: "stopped"}
			case "started between stops":
				current.State = "stopped"
				current.Events[1] = stop
				current.Events = append([]*fly.MachineEvent{{ID: "later", Type: "stop", Status: "stopped"}}, current.Events...)
			}
		}
	case "stopping":
		if elapsed < 71*time.Second {
			current.State = "stopping"
			current.Events = current.Events[1:]
		}
	case "late restart":
		if elapsed >= 3*time.Second {
			return m, nil
		}
	case "queued replacement":
		if elapsed >= 8*time.Second {
			current.Version, current.InstanceID = "v2", "v2"
		}
	case "lease expires":
		if elapsed >= 3*time.Second {
			time.Sleep(2 * time.Second)
		}
	case "requested exit", "requested monitor exit", "requested crash", "requested restart", "requested during restart",
		"conflicting exit payloads", "requested after replacement", "stale requested exit", "requested before crash", "requested after restart":
		// No separate stop event between the exit and the original Machine.
		current.Events = append(current.Events[:1], current.Events[2:]...)
		exit := &fly.MachineExitEvent{RequestedStop: true}
		event := current.Events[0]
		event.Request = &fly.MachineRequest{ExitEvent: exit}
		switch scenario {
		case "requested monitor exit":
			event.Request = &fly.MachineRequest{MonitorEvent: &fly.MachineMonitorEvent{ExitEvent: exit}}
		case "requested crash":
			event.Type = "crash"
		case "requested restart":
			exit.Restarting = true
		case "conflicting exit payloads":
			event.Request.MonitorEvent = &fly.MachineMonitorEvent{ExitEvent: &fly.MachineExitEvent{Restarting: true}}
		case "requested after replacement":
			current.Version, current.InstanceID = "v2", "v2"
		case "requested before crash":
			current.Events = append([]*fly.MachineEvent{{ID: "later", Type: "crash", Status: "stopped"}}, current.Events...)
		case "requested after restart":
			current.Events[1] = &fly.MachineEvent{ID: "restart", Type: "restart", Status: "stopping"}
		case "stale requested exit":
			current.Events[3] = &fly.MachineEvent{ID: "other", Type: "start", Status: "started"}
		}
	case "restart after stop":
		current.Events[0].Request = &fly.MachineRequest{ExitEvent: &fly.MachineExitEvent{Restarting: true}}
	case "monitor restart after stop", "late restart flag":
		current.Events[0].Type = "crash"
		if scenario == "monitor restart after stop" || elapsed >= 3*time.Second {
			current.Events[0].Request = &fly.MachineRequest{
				MonitorEvent: &fly.MachineMonitorEvent{ExitEvent: &fly.MachineExitEvent{Restarting: true}},
			}
		}
	case "restart pending":
		current.Events = current.Events[2:]
	case "restart stopping", "natural exit":
		current.Events = append(current.Events[:1], current.Events[2:]...)
	case "crash":
		current.Events[0].Type = "crash"
	case "restarted":
		current.Events[2] = &fly.MachineEvent{ID: "new", Type: "restart", Status: "starting"}
	case "missing history":
		current.Events = nil
	case "host unavailable":
		current.HostStatus = fly.HostStatusUnreachable
	case "legacy read":
		current.Version = ""
	case "conflicting version":
		current.InstanceID = "v2"
	case "no version":
		current.Version, current.InstanceID = "", ""
	case "replaced":
		current.Version, current.InstanceID = "v2", "v2"
	}

	return &current, nil
}

// Exercise the real DELETE transport with a verified, stopped Machine.
// A queued request must not be allowed to outlive the lease we checked.
func TestBlueGreenLostStopDeleteDeadline(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		lease, budget, elapsed time.Duration
		deletes                int
	}{
		{"lease nearly expired", time.Second, time.Minute, 0, 0},
		{"lease expires first", 5 * time.Second, time.Minute, 4 * time.Second, 1},
		{"shared deadline first", time.Minute, 3 * time.Second, 3 * time.Second, 1},
		{"abort during delete", time.Minute, time.Minute, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bg := newBlueGreenStrategy(&mockFlapsClient{}, 1)
			defer bg.ctrlcHook.Done()
			synctest.Test(t, func(t *testing.T) {
				bg.aborted = make(chan struct{})
				start := time.Now()
				deletes := 0
				api, err := flaps.NewWithOptions(t.Context(), flaps.NewClientOpts{Transport: updateOutcomeRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					var body string
					switch {
					case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/1/lease"):
						body = fmt.Sprintf(`{"status":"success","data":{"nonce":"held","version":"v1","expires_at":%d}}`, start.Add(tc.lease).Unix())
					case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/1"):
						body = `{"id":"1","version":"v1","state":"stopped","host_status":"ok","events":[{"id":"end","type":"stop","status":"stopped"},{"id":"first","type":"start","status":"started"}]}`
					case r.Method == http.MethodDelete:
						deletes++
						if nonce := r.Header[flaps.NonceHeader]; len(nonce) != 1 || nonce[0] != "held" || r.URL.Query().Get("kill") != "false" {
							t.Error("expected a leased, non-forced delete")
						}
						if tc.name == "abort during delete" {
							close(bg.aborted)
						}
						select {
						case <-r.Context().Done():
							return nil, r.Context().Err()
						case <-time.After(2 * time.Minute):
							return nil, errors.New("delete still pending past lease expiry")
						}
					default:
						return nil, fmt.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					}

					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				})})
				require.NoError(t, err)
				bg.flaps = api
				m := &fly.Machine{ID: "1", State: "started", Version: "v1", LeaseNonce: "held", Events: []*fly.MachineEvent{{ID: "first", Type: "start", Status: "started"}}}
				lm := machine.NewLeasableMachine(api, bg.io, bg.app.Name, m, false)
				bg.blueMachines[0].leasableMachine = lm
				bg.stopDeadline = start.Add(tc.budget)
				bg.stopErrors = map[string]error{"1": errors.New("lost stop response")}
				err = bg.DestroyBlueMachines(t.Context())
				if tc.name == "abort during delete" {
					require.ErrorIs(t, err, ErrAborted)
				} else {
					require.ErrorIs(t, err, context.DeadlineExceeded)
				}
				require.Equal(t, tc.deletes, deletes)
				require.Equal(t, tc.elapsed, time.Since(start))
				require.Contains(t, bg.stopErrors, "1")
			})
		})
	}
}
