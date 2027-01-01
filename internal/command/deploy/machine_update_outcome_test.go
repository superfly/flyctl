package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/statuslogger"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/iostreams"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

type updateOutcomeRoundTripFunc func(*http.Request) (*http.Response, error)

func (f updateOutcomeRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestIsPreservedStoppedUpdate(t *testing.T) {
	preserved := &fly.MachineEvent{Type: "update", Status: fly.MachineStateStopped, Source: "flyd"}

	tests := []struct {
		name    string
		machine *fly.Machine
		version string
		want    bool
	}{
		{
			name: "matching current update event",
			machine: &fly.Machine{
				State:   fly.MachineStateStopped,
				Version: "new-version",
				Config:  &fly.MachineConfig{},
				Events:  []*fly.MachineEvent{preserved},
			},
			version: "new-version",
			want:    true,
		},
		{
			name:    "missing machine declines",
			version: "new-version",
		},
		{
			name: "missing config declines",
			machine: &fly.Machine{
				State:   fly.MachineStateStopped,
				Version: "new-version",
				Events:  []*fly.MachineEvent{preserved},
			},
			version: "new-version",
		},
		{
			name: "scheduled update declines",
			machine: &fly.Machine{
				State:   fly.MachineStateStopped,
				Version: "new-version",
				Config:  &fly.MachineConfig{Schedule: "daily"},
				Events:  []*fly.MachineEvent{preserved},
			},
			version: "new-version",
		},
		{
			name: "newer lifecycle event declines",
			machine: &fly.Machine{
				State:   fly.MachineStateStopped,
				Version: "new-version",
				Config:  &fly.MachineConfig{},
				Events: []*fly.MachineEvent{
					{Type: "exit", Status: fly.MachineStateStopped, Source: "flyd"},
					preserved,
				},
			},
			version: "new-version",
		},
		{
			name: "different version declines",
			machine: &fly.Machine{
				State:   fly.MachineStateStopped,
				Version: "other-version",
				Config:  &fly.MachineConfig{},
				Events:  []*fly.MachineEvent{preserved},
			},
			version: "new-version",
		},
		{
			name: "non-flyd event declines",
			machine: &fly.Machine{
				State:   fly.MachineStateStopped,
				Version: "new-version",
				Config:  &fly.MachineConfig{},
				Events: []*fly.MachineEvent{
					{Type: "update", Status: fly.MachineStateStopped, Source: "user"},
				},
			},
			version: "new-version",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isPreservedStoppedUpdate(tc.machine, tc.version))
		})
	}
}

func TestSupportsPreservedStoppedUpdate(t *testing.T) {
	require.True(t, supportsPreservedStoppedUpdate("canary", fly.MachineStateStarted))
	require.True(t, supportsPreservedStoppedUpdate("rolling", "starting"))
	require.False(t, supportsPreservedStoppedUpdate("canary", "failed"))
	require.False(t, supportsPreservedStoppedUpdate("immediate", fly.MachineStateStarted))
}

func TestInPlaceUpdateReadinessWithZeroTimeout(t *testing.T) {
	t.Setenv("FLY_FLAPS_BASE_URL", "http://flaps.test")
	ios, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), ios)
	client, err := flaps.NewWithOptions(ctx, flaps.NewClientOpts{
		Transport: updateOutcomeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if err := req.Context().Err(); err != nil {
				return nil, err
			}
			if strings.HasSuffix(req.URL.Path, "/wait") {
				return machineResponse(req, ""), nil
			}

			return machineResponse(req, `{"id":"m1","version":"target","state":"stopped"}`), nil
		}),
	})
	require.NoError(t, err)
	md := &machineDeployment{app: &flaps.App{Name: "app"}, io: ios, flapsClient: client, waitTimeout: 0}
	previous := &fly.Machine{ID: "m1", Version: "previous"}
	target := &fly.Machine{ID: "m1", Version: "target"}
	entry := &machineUpdateEntry{
		previousMachine: previous,
		leasableMachine: machine.NewLeasableMachine(client, ios, "app", target, false),
		launchInput:     &fly.LaunchMachineInput{SkipLaunch: true},
	}
	logger := statuslogger.Create(ctx, 1, false)
	defer logger.Destroy(false)
	line := logger.Line(0)
	require.NoError(t, md.waitForMachine(ctx, entry, fly.MachineStateStopped, line))
	require.NoError(t, md.checkUpdatedMachine(ctx, ctx, previous, target, true, previous.State, line, ios, &healthcheckResult{}))
}

// Ensure readiness owns the state-wait operation even when a Machine intentionally stays stopped.
func TestWaitForMachineAcceptsPreservedStoppedUpdate(t *testing.T) {
	recorder := recordReadinessSpans(t)
	t.Setenv("FLY_FLAPS_BASE_URL", "http://flaps.test")

	ios, _, _, _ := iostreams.Test()
	const version = "01G6R2TQGS41MBQTCA55X8ZCZW"
	startedWaitObserved := make(chan struct{})
	var sawMachineGet atomic.Bool
	client, err := flaps.NewWithOptions(context.Background(), flaps.NewClientOpts{
		Transport: updateOutcomeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			state := req.URL.Query().Get("state")
			if state == fly.MachineStateStarted {
				close(startedWaitObserved)
				<-req.Context().Done()

				return nil, req.Context().Err()
			}
			if state == fly.MachineStateStopped {
				select {
				case <-startedWaitObserved:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}

				return machineResponse(req, ""), nil
			}

			sawMachineGet.Store(true)

			return machineResponse(req, `{"id":"machine-id","version":"`+version+`","state":"stopped","events":[{"type":"update","status":"stopped","source":"flyd"}],"config":{}}`), nil
		}),
	})
	require.NoError(t, err)
	entry := &machineUpdateEntry{
		leasableMachine: machine.NewLeasableMachine(client, ios, "app", &fly.Machine{
			ID:      "machine-id",
			Version: version,
		}, false),
		launchInput: &fly.LaunchMachineInput{},
	}
	md := &machineDeployment{
		app:             &flaps.App{Name: "app"},
		io:              ios,
		flapsClient:     client,
		strategy:        "canary",
		waitTimeout:     time.Second,
		skipSmokeChecks: true,
	}
	ctx := iostreams.NewContext(context.Background(), ios)
	line := statuslogger.Create(ctx, 1, false).Line(0)

	require.NoError(t, md.waitForMachine(ctx, entry, fly.MachineStateStarted, line))
	assertReadinessSpan(t, recorder)
	require.True(t, sawMachineGet.Load())
}

func TestWaitForStartedOrPreservedStoppedUpdateDeclinesNewerLifecycleEvent(t *testing.T) {
	t.Setenv("FLY_FLAPS_BASE_URL", "http://flaps.test")

	ios, _, _, _ := iostreams.Test()
	client, err := flaps.NewWithOptions(context.Background(), flaps.NewClientOpts{
		Transport: updateOutcomeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Query().Get("state") {
			case fly.MachineStateStarted:
				<-req.Context().Done()

				return nil, req.Context().Err()
			case fly.MachineStateStopped:
				return machineResponse(req, ""), nil
			default:
				return machineResponse(req, `{"id":"machine-id","version":"new-version","state":"stopped","events":[{"type":"exit","status":"stopped","source":"flyd"},{"type":"update","status":"stopped","source":"flyd"}],"config":{}}`), nil
			}
		}),
	})
	require.NoError(t, err)
	md := &machineDeployment{
		app:         &flaps.App{Name: "app"},
		flapsClient: client,
		strategy:    "canary",
	}
	lm := machine.NewLeasableMachine(client, ios, "app", &fly.Machine{
		ID:      "machine-id",
		Version: "new-version",
	}, false)

	preservedStopped, err := md.waitForStartedOrPreservedStoppedUpdate(
		context.Background(),
		lm,
		fly.MachineStateStarted,
		20*time.Millisecond,
		nil,
	)

	require.False(t, preservedStopped)
	require.Error(t, err)
}

// Ensure waits for the states a Machine didn't reach are canceled as the losers
// of a race, which keeps their spans from being exported as errors.
func TestMachineStateWaitsLoseRace(t *testing.T) {
	t.Setenv("FLY_FLAPS_BASE_URL", "http://flaps.test")

	for _, tc := range []struct {
		name   string
		losers int
		wait   func(context.Context, *machineDeployment, machine.LeasableMachine, statuslogger.StatusLine) error
	}{
		{"any good state", 2, func(ctx context.Context, _ *machineDeployment, lm machine.LeasableMachine, line statuslogger.StatusLine) error {
			state, err := waitForMachineState(ctx, lm, []string{"stopped", "started", "suspended"}, time.Minute, line)
			assert.Equal(t, fly.MachineStateStarted, state)

			return err
		}},
		{"started or left stopped", 1, func(ctx context.Context, md *machineDeployment, lm machine.LeasableMachine, _ statuslogger.StatusLine) error {
			preservedStopped, err := md.waitForStartedOrPreservedStoppedUpdate(ctx, lm, fly.MachineStateStarted, time.Minute, nil)
			assert.False(t, preservedStopped)

			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ios, _, _, _ := iostreams.Test()
			ctx := iostreams.NewContext(t.Context(), ios)
			waiting := make(chan struct{}, tc.losers)
			causes := make(chan error, tc.losers)
			client, err := flaps.NewWithOptions(ctx, flaps.NewClientOpts{
				Transport: updateOutcomeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Query().Get("state") == fly.MachineStateStarted {
						// Answer once the other waits are in flight.
						for range tc.losers {
							<-waiting
						}

						return machineResponse(req, ""), nil
					}
					waiting <- struct{}{}
					<-req.Context().Done()
					causes <- context.Cause(req.Context())

					return nil, req.Context().Err()
				}),
			})
			require.NoError(t, err)
			md := &machineDeployment{app: &flaps.App{Name: "app"}, flapsClient: client, strategy: "canary"}
			lm := machine.NewLeasableMachine(client, ios, "app", &fly.Machine{ID: "machine-id", Version: "new-version"}, false)
			line := statuslogger.Create(ctx, 1, false).Line(0)

			require.NoError(t, tc.wait(ctx, md, lm, line))
			for range tc.losers {
				require.ErrorIs(t, <-causes, tracing.ErrRaceDecided)
			}
		})
	}
}

// Ensure the recovery path also nests state checks beneath a dedicated readiness operation.
func TestUpdateMachineWChecksAcceptsPreservedStoppedUpdate(t *testing.T) {
	for _, strategy := range []string{"canary", "rolling"} {
		t.Run(strategy, func(t *testing.T) {
			testUpdateMachineWChecksAcceptsPreservedStoppedUpdate(t, strategy)
		})
	}
}

func testUpdateMachineWChecksAcceptsPreservedStoppedUpdate(t *testing.T, strategy string) {
	recorder := recordReadinessSpans(t)
	t.Setenv("FLY_FLAPS_BASE_URL", "http://flaps.test")

	ios, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), ios)
	const version = "01G6R2TQGS41MBQTCA55X8ZCZW"
	oldMachine := &fly.Machine{
		ID:         "machine-id",
		State:      fly.MachineStateStarted,
		LeaseNonce: "lease-nonce",
		HostStatus: fly.HostStatusOk,
		Config:     &fly.MachineConfig{Image: "image-v1"},
	}
	newMachine := &fly.Machine{
		ID:         oldMachine.ID,
		State:      fly.MachineStateStarted,
		HostStatus: fly.HostStatusOk,
		Config:     &fly.MachineConfig{Image: "image-v2"},
	}

	var sawSkipLaunch, sawMachineGet atomic.Bool
	client, err := flaps.NewWithOptions(context.Background(), flaps.NewClientOpts{
		Transport: updateOutcomeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodPost {
				var input fly.LaunchMachineInput
				require.NoError(t, json.NewDecoder(req.Body).Decode(&input))
				sawSkipLaunch.Store(input.SkipLaunch)

				return machineResponse(req, `{"id":"machine-id","version":"`+version+`","state":"created","config":{"image":"image-v2"}}`), nil
			}

			state := req.URL.Query().Get("state")
			if state != "" {
				if state == fly.MachineStateStopped {
					return machineResponse(req, ""), nil
				}
				<-req.Context().Done()

				return nil, req.Context().Err()
			}

			sawMachineGet.Store(true)

			return machineResponse(req, `{"id":"machine-id","version":"`+version+`","state":"stopped","events":[{"type":"update","status":"stopped","source":"flyd"}],"config":{"image":"image-v2"}}`), nil
		}),
	})
	require.NoError(t, err)
	md := &machineDeployment{
		app:         &flaps.App{Name: "app"},
		appConfig:   &appconfig.Config{AppName: "app"},
		flapsClient: client,
		io:          ios,
		strategy:    strategy,
		waitTimeout: 2 * time.Second,
	}
	line := statuslogger.Create(ctx, 1, false).Line(0)

	require.NoError(t, md.updateMachineWChecks(ctx, ctx, oldMachine, newMachine, false, oldMachine.State, line, ios, &healthcheckResult{}, newMachine.ID))
	assertReadinessSpan(t, recorder)
	require.False(t, sawSkipLaunch.Load(), "observed outcome must not rewrite retry-stable launch intent")
	require.True(t, sawMachineGet.Load())
}

func machineResponse(req *http.Request, body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func recordReadinessSpans(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		_ = provider.Shutdown(context.Background())
	})

	return recorder
}

func assertReadinessSpan(t *testing.T, recorder *tracetest.SpanRecorder) {
	t.Helper()
	var readiness, state sdktrace.ReadOnlySpan
	for _, span := range recorder.Ended() {
		switch span.Name() {
		case "deployment_readiness":
			readiness = span
		case "wait_for_machine_state":
			state = span
		}
	}
	require.NotNil(t, readiness)
	require.NotNil(t, state)
	require.Equal(t, readiness.SpanContext().SpanID(), state.Parent().SpanID())
}

// Both the canary refresh and a rolling retry can see a Machine that
// autostopped after the deploy decided to launch it.
func TestDeployRecoveryAfterAutostop(t *testing.T) {
	t.Setenv("FLY_FLAPS_BASE_URL", "http://flaps.test")
	const first, second = "autostop-first", "autostop-second"
	const accepted = "01G6R2TQGS41MBQTCA55X8ZCZW"
	for _, tc := range []struct {
		name, strategy, fault, wantErr string
		wantUpdates                    []string
	}{
		{"canary refresh", "canary", "", "", []string{first, second}},
		{"legacy canary refresh", "canary", "", "", []string{first, second}},
		{"legacy retry after supersession", "rolling", "before retry", "superseded: expected version " + accepted + ", found other", []string{first}},
		{"rolling retry", "rolling", "", "", []string{first, first}},
		{"canary changed before list", "canary", "before list", "superseded", []string{first}},
		{"canary changed after list", "canary", "before grant", "lease or version changed", []string{first}},
		{"canary changed on reacquisition", "canary", "lease retry", "lease or version changed", []string{first}},
		{"canary lost lease", "canary", "lost lease", "lease or version changed", []string{first}},
		{"canary lease check failed", "canary", "read failed", "could not verify lease", []string{first}},
		{"rolling retry after supersession", "rolling", "before retry", "superseded", []string{first}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := withQuietIOStreams(t.Context())
			ios := iostreams.FromContext(ctx)
			ids := []string{first}
			if tc.strategy == "canary" {
				ids = append(ids, second)
			}
			legacy := strings.HasPrefix(tc.name, "legacy ")
			// A healthy canary can reuse its checks after the second list.
			healthyCanary := tc.strategy == "canary" && tc.fault != "before list"
			waitClient, err := flaps.NewWithOptions(ctx, flaps.NewClientOpts{
				Transport: updateOutcomeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					state := "stopped"
					if healthyCanary && strings.HasSuffix(req.URL.Path, "/"+first+"/wait") {
						state = "started"
					}
					if req.URL.Query().Get("state") != state {
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
					assert.Equal(t, accepted, req.URL.Query().Get("version"))

					return machineResponse(req, ""), nil
				}),
			})
			require.NoError(t, err)
			wantLists := 2
			if tc.fault == "lease retry" {
				wantLists++
			}
			var lists, leaseChecks int
			var grants, releases atomic.Int32
			var updates []string
			live := map[string]*fly.Machine{}
			// Another update can copy the deploy tag while changing the image.
			supersede := func() {
				m := *live[first]
				m.Version = "other"
				m.Config = machine.CloneConfig(m.Config)
				m.Config.Image = "other"
				live[first] = &m
			}
			client := &mock.FlapsClient{
				ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
					lists++
					if tc.fault == "before list" && lists == 2 {
						supersede()
					}
					var result []*fly.Machine
					for _, id := range ids {
						m := *live[id]
						if lists > 1 {
							if legacy {
								m.InstanceID, m.Version = m.Version, ""
							}
							m.State = "stopped"
						}
						result = append(result, &m)
					}

					return result, nil
				},
				AcquireLeaseFunc: func(_ context.Context, _, id string, _ *int) (*fly.MachineLease, error) {
					if tc.fault == "lease retry" && lists == 2 && id == first {
						return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusNotFound, OriginalError: errors.New("machine not found")}
					}
					grants.Add(1)

					return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: id}}, nil
				},
				FindLeaseFunc: func(_ context.Context, _, id string) (*fly.MachineLease, error) {
					leaseChecks++
					assert.Equal(t, first, id)
					assert.Equal(t, wantLists, lists)
					data := &fly.MachineLeaseData{Nonce: id, Version: live[id].Version}
					switch tc.fault {
					case "before grant", "lease retry":
						data.Version = "other"
					case "lost lease":
						data.Nonce = "other"
					case "read failed":
						return nil, errors.New("read failed")
					}

					return &fly.MachineLease{Status: "success", Data: data}, nil
				},
				ReleaseLeaseFunc: func(_ context.Context, _, id, nonce string) error {
					assert.Equal(t, id, nonce)
					releases.Add(1)

					return nil
				},
				UpdateFunc: func(_ context.Context, _ string, input fly.LaunchMachineInput, nonce string) (*fly.Machine, error) {
					assert.Equal(t, input.ID, nonce)
					assert.False(t, input.SkipLaunch)
					updates = append(updates, input.ID)
					if tc.strategy == "rolling" && tc.fault == "" && lists == 1 {
						return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusConflict, OriginalError: errors.New("conflict")}
					}
					m := &fly.Machine{
						ID: input.ID, State: "stopped", HostStatus: fly.HostStatusOk, Version: accepted, Config: input.Config,
						Events: []*fly.MachineEvent{{Type: "update", Status: "stopped", Source: "flyd"}},
					}
					if healthyCanary && input.ID == first {
						m.State = "started"
						m.Events = nil
						m.Checks = []*fly.MachineCheckStatus{{Name: "alive", Status: fly.Passing}}
					}
					live[m.ID] = m
					if legacy {
						response := *m
						response.InstanceID, response.Version = m.Version, ""
						return &response, nil
					}

					return m, nil
				},
				WaitFunc: waitClient.Wait,
				GetFunc: func(_ context.Context, _, id string) (*fly.Machine, error) {
					if tc.fault == "before retry" && lists == 1 {
						supersede()
					}

					return live[id], nil
				},
			}
			md := &machineDeployment{
				app: &flaps.App{Name: "app"}, appConfig: &appconfig.Config{AppName: "app"},
				io: ios, colorize: ios.ColorScheme(), flapsClient: client, strategy: tc.strategy, deployRetries: 1,
				maxUnavailable: 1, skipSmokeChecks: true, waitTimeout: 5 * time.Second, leaseTimeout: time.Minute, leaseDelayBetween: time.Hour,
			}
			var entries machineUpdateEntries
			for _, id := range ids {
				t.Cleanup(func() { healthChecksPassed.Delete(id) })
				live[id] = &fly.Machine{ID: id, State: "started", HostStatus: fly.HostStatusOk, Version: "old", Config: &fly.MachineConfig{Image: "old"}}
				plan := *live[id]
				entries = append(entries, &machineUpdateEntry{
					leasableMachine: machine.NewLeasableMachine(client, ios, "app", &plan, false),
					launchInput:     &fly.LaunchMachineInput{Config: &fly.MachineConfig{Image: "new", Checks: map[string]fly.MachineCheck{"alive": {Type: fly.Pointer("tcp")}}}},
				})
			}
			err = md.updateExistingMachines(ctx, entries)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, wantLists, lists)
			require.Equal(t, grants.Load(), releases.Load())
			if healthyCanary {
				require.Equal(t, 1, leaseChecks)
			} else {
				require.Zero(t, leaseChecks)
			}
			require.Equal(t, tc.wantUpdates, updates)
		})
	}
}
