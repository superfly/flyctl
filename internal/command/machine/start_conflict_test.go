package machine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestMayAlreadyBeStarting(t *testing.T) {
	const created = "unable to start machine from current state: 'created'"
	for _, tc := range []struct {
		status  int
		message string
		want    bool
	}{
		{http.StatusPreconditionFailed, "failed_precondition: " + created, true},
		{http.StatusPreconditionFailed, created, true},
		{http.StatusConflict, created, false},
		{http.StatusPreconditionFailed, "unable to start machine from current state: 'stopping'", false},
		{http.StatusPreconditionFailed, "machine getting replaced, refusing to start", false},
		{http.StatusConflict, "aborted: machine still attempting to start", true},
		{http.StatusConflict, "machine still attempting to start", true},
		{http.StatusRequestTimeout, "deadline_exceeded: machine still starting", true},
		{http.StatusRequestTimeout, "deadline_exceeded: failed to wait for machine to be started", true},
		{http.StatusRequestTimeout, "machine still starting", false},
		{http.StatusRequestTimeout, "failed to wait for machine to be started", false},
		{http.StatusConflict, "deadline_exceeded: machine still starting", false},
	} {
		err := fmt.Errorf("start: %w", &flaps.FlapsError{ResponseStatusCode: tc.status, OriginalError: errors.New(tc.message)})
		message := startPreconditionMessage(err)
		if got := message == refusedWhileCreated || message == buildNotReady || startAlreadyInProgress(err) || startTimedOutWhileStarting(err); got != tc.want {
			t.Errorf("status %d, message %q: got %v, want %v", tc.status, tc.message, got, tc.want)
		}
	}
}

func TestStartSelectedAfterRequestTimeout(t *testing.T) {
	testStartSelectedAfterRequestTimeout(t, "deadline_exceeded: machine still starting")
}

func TestStartSelectedAfterInitWaitTimeout(t *testing.T) {
	testStartSelectedAfterRequestTimeout(t, "deadline_exceeded: failed to wait for machine to be started")
}

func testStartSelectedAfterRequestTimeout(t *testing.T, message string) {
	const path = "/v1/apps/test-app/machines/test-machine"
	starts, waits := 0, 0
	client, err := flaps.NewWithOptions(t.Context(), flaps.NewClientOpts{Transport: startTransport(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, "{}"
		switch r.Method + " " + r.URL.Path {
		case "POST " + path + "/start":
			starts++
			status = http.StatusRequestTimeout
			body = fmt.Sprintf(`{"error":%q}`, message)
		case "GET " + path + "/wait":
			waits++
			require.Equal(t, "v1", r.URL.Query().Get("version"))
			require.Equal(t, []string{"started"}, r.URL.Query()["state"])
		default:
			return nil, fmt.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}

		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})})
	require.NoError(t, err)
	cmd := newStart()
	require.NoError(t, cmd.ParseFlags([]string{"test-machine"}))
	ios, _, out, _ := iostreams.Test()
	ctx := iostreams.NewContext(flag.NewContext(t.Context(), cmd.Flags()), ios)
	err = startSelected(flapsutil.NewContextWithClient(ctx, client), "test-app", &fly.Machine{ID: "test-machine", Version: "v1", LeaseNonce: "held"}, false)
	require.NoError(t, err)
	require.Equal(t, 1, starts)
	require.Equal(t, 1, waits)
	require.Contains(t, out.String(), "test-machine has been started")
}

func TestStartOnlyRewritesCapacityErrors(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		err        error
	}{
		{"capacity", "lack of capacity", errors.New("could not reserve resource for machine: insufficient memory")},
		{"start timeout", "failed to wait for machine to be started", &flaps.FlapsError{
			ResponseStatusCode: http.StatusRequestTimeout,
			OriginalError:      errors.New("deadline_exceeded: failed to wait for machine to be started"),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &mock.FlapsClient{
				StartFunc: func(context.Context, string, string, string) (*fly.MachineStartResponse, error) {
					return nil, tc.err
				},
			}
			err := Start(flapsutil.NewContextWithClient(t.Context(), client), "app", &fly.Machine{ID: "machine"})
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestStartAfterRefusal(t *testing.T) {
	original := &fly.Machine{ID: "machine", Version: "v1", LeaseNonce: "original"}
	for _, tc := range []struct {
		name, state, version, nonce         string
		wantConfirmed, wantRetry, wantError bool
	}{
		{"launching create", "started", "v1", "original", true, false, false},
		{"skip launch", "stopped", "v1", "original", false, true, false},
		{"replacement", "stopped", "v2", "original", false, false, true},
		{"different lease", "stopped", "v1", "other", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			starts := 0
			client := &mock.FlapsClient{
				GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
					return &fly.Machine{ID: original.ID, HostStatus: fly.HostStatusOk, State: tc.state, Version: tc.version}, nil
				},
				FindLeaseFunc: func(context.Context, string, string) (*fly.MachineLease, error) {
					return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: tc.nonce, Version: tc.version, ExpiresAt: time.Now().Add(time.Minute).Unix()}}, nil
				},
				StartFunc: func(_ context.Context, app, id, nonce string) (*fly.MachineStartResponse, error) {
					if app != "app" || id != original.ID || nonce != original.LeaseNonce {
						t.Fatalf("unexpected start target or lease")
					}
					starts++
					return &fly.MachineStartResponse{}, nil
				},
			}
			confirmed, err := startIfStillIn(flapsutil.NewContextWithClient(t.Context(), client), "app", original, fly.MachineStateStopped)
			if confirmed != tc.wantConfirmed || (err != nil) != tc.wantError || (starts == 1) != tc.wantRetry || starts > 1 {
				t.Fatalf("confirmed=%v starts=%d err=%v", confirmed, starts, err)
			}
		})
	}
}

type startTransport func(*http.Request) (*http.Response, error)

func (f startTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRunMachineStartDuringBuild(t *testing.T) {
	const created = "unable to start machine from current state: 'created'"
	const building = "machine build not ready, retry the start request"
	for _, tc := range []struct {
		name, initialState, refusal, settledState string
		retryRefused                              bool
		wantStarts, wantWaits                     int
	}{
		{"created then started", "created", created, "started", false, 1, 1},
		{"building then started", "stopped", building, "started", false, 1, 0},
		{"created then stopped", "created", created, "stopped", false, 2, 1},
		{"build finishes", "stopped", building, "stopped", false, 2, 0},
		{"build still pending", "stopped", building, "stopped", true, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const path = "/v1/apps/test-app/machines/test-machine"
			state := tc.initialState
			starts, waits := 0, 0
			client, err := flaps.NewWithOptions(t.Context(), flaps.NewClientOpts{Transport: startTransport(func(r *http.Request) (*http.Response, error) {
				status, body := http.StatusOK, "{}"
				switch r.Method + " " + r.URL.Path {
				case "GET " + path:
					body = fmt.Sprintf(`{"id":"test-machine","instance_id":"v1","version":"v1","host_status":"ok","state":%q}`, state)
				case "POST " + path + "/lease", "GET " + path + "/lease":
					body = fmt.Sprintf(`{"data":{"nonce":"held","version":"v1","expires_at":%d}}`, time.Now().Add(time.Minute).Unix())
				case "POST " + path + "/start":
					starts++
					require.Equal(t, []string{"held"}, r.Header[flaps.NonceHeader])
					if starts == 1 || tc.retryRefused {
						require.Equal(t, tc.initialState, state)
						status = http.StatusPreconditionFailed
						body = fmt.Sprintf(`{"error":%q}`, "failed_precondition: "+tc.refusal)
						if tc.refusal == building {
							state = tc.settledState
						}
					} else {
						require.Equal(t, "stopped", state)
						state = "started"
					}
				case "GET " + path + "/wait":
					require.Equal(t, 1, starts)
					require.Equal(t, "v1", r.URL.Query().Get("version"))
					require.ElementsMatch(t, []string{"started", "stopped"}, r.URL.Query()["state"])
					waits++
					state = tc.settledState
				case "DELETE " + path + "/lease":
				default:
					return nil, fmt.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}

				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})})
			require.NoError(t, err)
			cmd := newStart()
			require.NoError(t, cmd.ParseFlags([]string{"test-machine"}))
			ios, _, out, _ := iostreams.Test()
			ctx := iostreams.NewContext(flag.NewContext(t.Context(), cmd.Flags()), ios)
			ctx = appconfig.WithName(ctx, "test-app")
			err = runMachineStart(flapsutil.NewContextWithClient(ctx, client))
			require.Equal(t, tc.wantWaits, waits)
			require.Equal(t, tc.wantStarts, starts)
			if tc.retryRefused {
				require.ErrorContains(t, err, "failed_precondition: "+tc.refusal)
				require.NotContains(t, out.String(), "test-machine has been started")
				return
			}
			require.NoError(t, err)
			require.Contains(t, out.String(), "test-machine has been started")
		})
	}
}

func TestRunMachineStartDuringReplacement(t *testing.T) {
	for _, tc := range []struct {
		name, successor                   string
		cancel, leaseChanged, refuseAgain bool
	}{
		{name: "GET before marker", successor: "stopped"},
		{name: "already started", successor: "started"},
		{name: "canceled", cancel: true},
		{name: "timeout"},
		{name: "lease changed", successor: "stopped", leaseChanged: true},
		{name: "second replacement", successor: "stopped", refuseAgain: true},
	} {
		test := func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			const prefix = "/v1/apps/test-app/machines/"
			const refusal = `{"error":"failed_precondition: machine getting replaced, refusing to start. Retry the start request after the replacement finishes"}`
			var mu sync.Mutex
			holds := map[string]string{}
			starts := map[string]int{}
			waits := map[string]int{}
			healthReads := 0
			began := time.Now()
			version := "v1"
			client, err := flaps.NewWithOptions(ctx, flaps.NewClientOpts{Transport: startTransport(func(r *http.Request) (*http.Response, error) {
				mu.Lock()
				defer mu.Unlock()
				id, action, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, prefix), "/")
				status, body := 200, "{}"
				switch r.Method + " " + action {
				case "GET ":
					state, checks := "stopped", "[]"
					if id == "target" && starts[id] > 0 {
						if version == "v1" {
							require.Empty(t, holds, "all original leases must be released before recovery")
							require.Equal(t, 1, starts["other"])
							if tc.cancel {
								cancel()
								state = "replacing"
							} else if tc.name != "timeout" && time.Since(began) >= 30*time.Second {
								version = "v2"
								state = tc.successor
							}
						} else {
							state = "started"
							if !tc.leaseChanged {
								healthReads++
							}
						}
						checks = `[{"name":"ready","status":"passing"}]`
					}
					body = fmt.Sprintf(`{"id":%q,"instance_id":%q,"version":%q,"state":%q,"host_status":"ok","checks":%s}`, id, version, version, state, checks)
				case "POST lease":
					require.Empty(t, holds[id])
					holds[id] = id + "-" + version
					v := version
					if tc.leaseChanged && version == "v2" {
						v = "v3"
					}
					body = fmt.Sprintf(`{"data":{"nonce":%q,"version":%q}}`, holds[id], v)
				case "DELETE lease":
					require.NotEmpty(t, holds[id])
					require.Equal(t, []string{holds[id]}, r.Header[flaps.NonceHeader])
					delete(holds, id)
				case "POST start":
					require.Equal(t, id+"-"+version, holds[id])
					require.Equal(t, []string{holds[id]}, r.Header[flaps.NonceHeader])
					starts[id]++
					if id == "target" && (starts[id] == 1 || tc.refuseAgain) {
						status = 412
						body = refusal
					}
				case "GET wait":
					require.Equal(t, []string{"started"}, r.URL.Query()["state"])
					waits[id]++
					if id == "target" {
						time.Sleep(35 * time.Second)
						require.NoError(t, r.Context().Err())
					}
				default:
					return nil, fmt.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}

				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})})
			require.NoError(t, err)
			cmd := newStart()
			require.NoError(t, cmd.ParseFlags([]string{"--wait", "target", "other"}))
			ios, _, out, _ := iostreams.Test()
			ctx = iostreams.NewContext(flag.NewContext(ctx, cmd.Flags()), ios)
			ctx = appconfig.WithName(ctx, "test-app")
			err = runMachineStart(flapsutil.NewContextWithClient(ctx, client))
			require.Empty(t, holds)
			require.NotContains(t, out.String(), "Releasing lease")
			require.Equal(t, 1, starts["other"])
			require.Equal(t, 1, waits["other"])
			switch {
			case tc.name == "timeout":
				require.Equal(t, time.Minute, time.Since(began))
				require.True(t, refusedReplacementStart(err))
				require.NotErrorIs(t, err, context.DeadlineExceeded)
				require.ErrorContains(t, err, "Retry the start request")
			case tc.cancel:
				require.ErrorIs(t, err, context.Canceled)
			case tc.leaseChanged:
				require.ErrorContains(t, err, "changed while acquiring")
			case tc.refuseAgain:
				require.True(t, refusedReplacementStart(err))
			default:
				require.NoError(t, err)
				require.Equal(t, 1, healthReads)
				require.Contains(t, out.String(), "target has been started")
			}
			if tc.successor == "stopped" && !tc.leaseChanged {
				require.Equal(t, 2, starts["target"])
				if !tc.refuseAgain {
					require.Equal(t, 1, waits["target"])
				}
			} else {
				require.Equal(t, 1, starts["target"])
				require.Zero(t, waits["target"])
			}
		}
		t.Run(tc.name, func(t *testing.T) { synctest.Test(t, test) })
	}
}

func TestRefusedReplacementStart(t *testing.T) {
	const refusal = "machine getting replaced, refusing to start"
	for _, tc := range []struct {
		status  int
		message string
		want    bool
	}{
		{412, refusal, true},
		{412, "failed_precondition: " + refusal + ". Retry the start request after the replacement finishes", true},
		{409, refusal, false},
		{412, "machine changed while waiting for build; retry the start request", false},
		{412, refusal + " for another reason", false},
	} {
		err := &flaps.FlapsError{ResponseStatusCode: tc.status, OriginalError: errors.New(tc.message)}
		require.Equal(t, tc.want, refusedReplacementStart(err), "%d %s", tc.status, tc.message)
	}
}

func TestStartRefusedWhileStopping(t *testing.T) {
	const stopping = "unable to start machine from current state: 'stopping'"
	for _, tc := range []struct {
		status  int
		message string
		want    bool
	}{
		{412, "failed_precondition: " + stopping, true},
		{412, stopping, true},
		{409, stopping, false},
		{412, "machine still stopping, refusing to start", true},
		{412, "unable to start machine from current state: 'created'", false},
	} {
		err := fmt.Errorf("start: %w", &flaps.FlapsError{ResponseStatusCode: tc.status, OriginalError: errors.New(tc.message)})
		require.Equal(t, tc.want, startRefusedWhileStopping(err), "%d %s", tc.status, tc.message)
	}
}

func TestRunMachineStartStoppingReplay(t *testing.T) {
	const refusal = "failed_precondition: unable to start machine from current state: 'stopping'"
	for _, tc := range []struct {
		name, state, version, startError, getError, wantError string
		underLeaseState, underLeaseVersion, afterRetryVersion string
		retryError                                            string
		waitError                                             error
		batch, noWait, cancelRetry, slowStop                  bool
		retryStopping, retryStatus                            int
		wantReads, wantWaits, wantStarts                      int
	}{
		{name: "default starts after stop", state: "stopped", version: "v1", noWait: true, wantReads: 2, wantWaits: 1, wantStarts: 2},
		{name: "start finishes after stop wait deadline", state: "stopped", version: "v1", slowStop: true, noWait: true, wantReads: 2, wantWaits: 1, wantStarts: 2},
		{name: "late 503 does not replay start", state: "stopped", version: "v1", slowStop: true, retryStatus: 503, retryError: "upstream unavailable", noWait: true, wantError: "upstream unavailable", wantReads: 2, wantWaits: 1, wantStarts: 2},
		{name: "late stopping refusal ends polling", state: "stopped", version: "v1", slowStop: true, retryStopping: 1, noWait: true, wantError: context.DeadlineExceeded.Error(), wantReads: 2, wantWaits: 1, wantStarts: 2},
		{name: "stop FSM refusal", state: "stopped", version: "v1", startError: "machine still stopping, refusing to start", noWait: true, wantReads: 2, wantWaits: 1, wantStarts: 2},
		{name: "stop FSM still running", state: "stopped", version: "v1", startError: "machine still stopping, refusing to start", retryStopping: 2, noWait: true, wantReads: 4, wantWaits: 1, wantStarts: 4},
		{name: "version changes while stop FSM runs", state: "stopped", version: "v1", startError: "machine still stopping, refusing to start", afterRetryVersion: "v2", retryStopping: 1, noWait: true, wantError: "changed version", wantReads: 3, wantWaits: 1, wantStarts: 2},
		{name: "canceled while stop FSM runs", state: "stopped", version: "v1", startError: "machine still stopping, refusing to start", retryStopping: 1, cancelRetry: true, noWait: true, wantError: context.Canceled.Error(), wantReads: 2, wantWaits: 1, wantStarts: 2},
		{name: "wait starts after stop", state: "stopped", version: "v1", wantReads: 3, wantWaits: 2, wantStarts: 2},
		{name: "same version started after batch release", state: "started", version: "v1", batch: true, wantReads: 2, wantWaits: 1, wantStarts: 1},
		{name: "started before reacquisition", state: "stopped", version: "v1", underLeaseState: "started", noWait: true, wantReads: 2, wantWaits: 1, wantStarts: 1},
		{name: "changed before retry", state: "stopped", version: "v1", underLeaseVersion: "v2", noWait: true, wantError: "changed version", wantReads: 2, wantWaits: 1, wantStarts: 1},
		{name: "retry rate limited", state: "stopped", version: "v1", retryStatus: 429, retryError: "resource_exhausted: rate limit exceeded", noWait: true, wantError: "rate limit exceeded", wantReads: 2, wantWaits: 1, wantStarts: 2},
		{name: "successor started", state: "started", version: "v2", wantError: refusal, wantReads: 1, wantWaits: 1, wantStarts: 1},
		{name: "ordinary stop times out", waitError: context.DeadlineExceeded, wantError: refusal, wantWaits: 1, wantStarts: 1},
		{name: "cancel during wait", waitError: context.Canceled, wantError: context.Canceled.Error(), wantWaits: 1, wantStarts: 1},
		{name: "confirm fails", getError: "machine not found", wantError: refusal, wantReads: 1, wantWaits: 1, wantStarts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				startError := tc.startError
				if startError == "" {
					startError = refusal
				}

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var mu sync.Mutex
				holds := map[string]bool{}
				starts := map[string]int{}
				reads := 0
				waits := 0
				began := time.Now()
				client, err := flaps.NewWithOptions(ctx, flaps.NewClientOpts{Transport: startTransport(func(r *http.Request) (*http.Response, error) {
					mu.Lock()
					defer mu.Unlock()
					status, body := 200, "{}"
					id, action, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1/apps/test-app/machines/"), "/")
					switch r.Method + " " + action {
					case "GET ":
						state, version, checks := "stopping", "v1", "[]"
						if id == "other" {
							state = "stopped"
						}
						if id == "target" && starts[id] > 0 {
							if reads == 0 {
								require.Empty(t, holds)
							}
							reads++
							if tc.getError != "" {
								status, body = 404, fmt.Sprintf(`{"error":%q}`, tc.getError)
								break
							}
							state, version = tc.state, tc.version
							if holds[id] && tc.underLeaseState != "" {
								state = tc.underLeaseState
							}
							if holds[id] && tc.underLeaseVersion != "" {
								version = tc.underLeaseVersion
							}
							if starts[id] > 1 && tc.afterRetryVersion != "" {
								version = tc.afterRetryVersion
							}
							if starts[id] > 1+tc.retryStopping {
								state = "started"
							}
							checks = `[{"name":"ready","status":"passing"}]`
						}
						body = fmt.Sprintf(`{"id":%q,"instance_id":%q,"version":%q,"state":%q,"host_status":"ok","checks":%s}`, id, version, version, state, checks)
					case "GET wait":
						if id == "other" {
							break
						}
						if tc.batch && waits == 0 {
							require.Equal(t, 1, starts["other"])
						}
						if waits == 0 {
							require.Empty(t, holds)
							require.Equal(t, "v1", r.URL.Query().Get("version"))
							require.Equal(t, []string{"started", "stopped"}, r.URL.Query()["state"])
						} else {
							require.True(t, holds[id])
							require.Equal(t, []string{"started"}, r.URL.Query()["state"])
						}
						if tc.slowStop && waits == 0 {
							time.Sleep(59 * time.Second)
						}
						waits++
						switch tc.waitError {
						case context.Canceled:
							cancel()
							return nil, r.Context().Err()
						case context.DeadlineExceeded:
							<-r.Context().Done()
							return nil, r.Context().Err()
						}
					case "GET lease":
						require.True(t, holds[id])
						body = fmt.Sprintf(`{"data":{"nonce":"nonce","version":"v1","expires_at":%d}}`, time.Now().Add(time.Minute).Unix())
					case "POST lease":
						holds[id] = true
						body = `{"data":{"nonce":"nonce","version":"v1"}}`
					case "DELETE lease":
						delete(holds, id)
					case "POST start":
						require.True(t, holds[id])
						starts[id]++
						if starts[id] == 2 && tc.slowStop {
							select {
							case <-time.After(2 * time.Second):
							case <-r.Context().Done():
								return nil, r.Context().Err()
							}
						}
						if starts[id] == 2 && tc.retryStatus != 0 {
							status, body = tc.retryStatus, fmt.Sprintf(`{"error":%q}`, tc.retryError)
							break
						}
						if starts[id] > 1 && starts[id] <= 1+tc.retryStopping {
							status, body = 412, fmt.Sprintf(`{"error":%q}`, "failed_precondition: machine still stopping, refusing to start")
							if tc.cancelRetry {
								cancel()
							}
							break
						}
						if id == "other" || starts[id] > 1 {
							break
						}
						status = 412
						body = fmt.Sprintf(`{"error":%q}`, startError)
					default:
						return nil, fmt.Errorf("unexpected %s %s", r.Method, r.URL.Path)
					}

					return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				})})
				require.NoError(t, err)
				cmd := newStart()
				args := []string{"target"}
				if !tc.noWait {
					args = append([]string{"--wait"}, args...)
				}
				if tc.batch {
					args = append(args, "other")
				}
				require.NoError(t, cmd.ParseFlags(args))
				ios, _, out, _ := iostreams.Test()
				ctx = iostreams.NewContext(flag.NewContext(ctx, cmd.Flags()), ios)
				ctx = appconfig.WithName(ctx, "test-app")
				err = runMachineStart(flapsutil.NewContextWithClient(ctx, client))
				require.Empty(t, holds)
				require.Equal(t, tc.wantStarts, starts["target"])
				require.Equal(t, tc.wantReads, reads)
				require.Equal(t, tc.wantWaits, waits)
				if tc.wantError == "" {
					require.NoError(t, err)
					require.Contains(t, out.String(), "target has been started")
				} else {
					require.ErrorContains(t, err, tc.wantError)
					require.NotContains(t, out.String(), "target has been started")
				}
				if tc.waitError == context.Canceled || tc.cancelRetry {
					require.ErrorIs(t, err, context.Canceled)
				}
				if tc.waitError == context.DeadlineExceeded {
					require.Equal(t, time.Minute, time.Since(began))
				}
				if tc.getError != "" {
					require.ErrorContains(t, err, tc.getError)
				}
			})
		})
	}
}
