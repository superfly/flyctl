package deploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go.opentelemetry.io/otel/attribute"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

// blueGreenOutputBuffer accepts the real deployment's concurrent output while
// preserving the fixture's captured text for assertions.
type blueGreenOutputBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *blueGreenOutputBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buffer.Write(p)
}

func (b *blueGreenOutputBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buffer.String()
}

func blueGreenTestStreams() *iostreams.IOStreams {
	streams, _, _, _ := iostreams.Test()
	streams.Out = &blueGreenOutputBuffer{}
	streams.ErrOut = &blueGreenOutputBuffer{}

	return streams
}

func TestDeployLaunchDoesNotReplayServiceUnavailable(t *testing.T) {
	for _, strategy := range []string{"planned", "blue-green"} {
		t.Run(strategy, func(t *testing.T) {
			posts := 0
			client, err := flaps.NewWithOptions(t.Context(), flaps.NewClientOpts{
				Transport: updateOutcomeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.Method == http.MethodGet {
						return machineResponse(req, "[]"), nil
					}
					require.Equal(t, http.MethodPost, req.Method)
					posts++
					resp := machineResponse(req, `{"error":"unavailable"}`)
					resp.StatusCode = http.StatusServiceUnavailable

					return resp, nil
				}),
			})
			require.NoError(t, err)
			app := &flaps.App{Name: "test-app"}
			input := fly.LaunchMachineInput{Config: &fly.MachineConfig{}}
			if strategy == "planned" {
				md := &machineDeployment{app: app, flapsClient: client}
				_, err = md.launchPlannedMachine(t.Context(), input)
			} else {
				bg := &blueGreen{app: app, flaps: client}
				_, err = bg.launchGreenMachineWithRetry(t.Context(), &input, "test-launch")
			}
			require.Error(t, err)
			require.Equal(t, 1, posts)
		})
	}
}

// Exercise the worker pool and fly-go together. Each wave of healthy creates
// fits the wait timeout, but the whole pool takes longer than one timeout.
func TestBlueGreenCreateDeadline(t *testing.T) {
	for _, tc := range []string{"healthy", "stalled", "abort POST", "abort lookup", "parent deadline", "rejected"} {
		t.Run(tc, func(t *testing.T) {
			bg := newBlueGreenStrategy(&mockFlapsClient{}, 6)
			defer bg.ctrlcHook.Done()
			synctest.Test(t, func(t *testing.T) {
				var posts, reads atomic.Int32
				abort := make(chan struct{})
				start := time.Now()
				client, err := flaps.NewWithOptions(t.Context(), flaps.NewClientOpts{
					Transport: updateOutcomeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
						ctx := req.Context()
						if req.Method == http.MethodGet {
							reads.Add(1)
							if tc == "abort lookup" {
								close(abort)
							}
							<-ctx.Done()

							return nil, ctx.Err()
						}
						n := posts.Add(1)
						if n < 6 || tc == "healthy" {
							select {
							case <-time.After(4 * time.Minute):
								return machineResponse(req, fmt.Sprintf(`{"id":"green-%d","config":{}}`, n)), nil
							case <-ctx.Done():
								return nil, ctx.Err()
							}
						}
						if tc == "abort POST" {
							time.Sleep(4*time.Minute + time.Second)
							close(abort)
						}
						<-ctx.Done()
						if tc == "rejected" {
							resp := machineResponse(req, `{"error":"denied"}`)
							resp.StatusCode = http.StatusForbidden
							return resp, nil
						}

						return nil, ctx.Err()
					}),
				})
				require.NoError(t, err)
				bg.flaps = client
				bg.aborted = abort
				bg.timeout = 5 * time.Minute
				budget := 20 * time.Minute
				if tc == "parent deadline" {
					budget = 12*time.Minute + time.Second
				}
				ctx, cancel := context.WithTimeout(t.Context(), budget)
				defer cancel()
				err = bg.CreateGreenMachines(ctx)
				require.EqualValues(t, 6, posts.Load())
				if tc == "healthy" {
					require.NoError(t, err)
					require.Len(t, bg.greenMachines, 6)
					require.Zero(t, reads.Load())
					return
				}
				require.Len(t, bg.greenMachines, 5)
				switch tc {
				case "stalled":
					require.ErrorIs(t, err, context.DeadlineExceeded)
					require.Equal(t, 14*time.Minute, time.Since(start))
					require.EqualValues(t, 1, reads.Load())
				case "abort POST":
					require.ErrorIs(t, err, ErrAborted)
					require.Equal(t, 12*time.Minute+time.Second, time.Since(start))
					require.Zero(t, reads.Load())
				case "abort lookup":
					require.ErrorIs(t, err, ErrAborted)
					require.Equal(t, 13*time.Minute, time.Since(start))
					require.EqualValues(t, 1, reads.Load())
				case "parent deadline":
					require.ErrorIs(t, err, context.DeadlineExceeded)
					require.Zero(t, reads.Load())
					require.False(t, bg.launchTimedOut.Load())
				case "rejected":
					require.ErrorContains(t, err, "denied")
					require.Zero(t, reads.Load())
					require.False(t, bg.launchTimedOut.Load())
				}
			})
		})
	}
}

func TestGreenLaunchConfirmationAfterRequestTimeout(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		want    bool
	}{
		{"late visibility", 5 * time.Minute, true},
		{"late after local deadline", 5 * time.Minute, true},
		{"short wait", 4 * time.Second, false},
		{"duplicate tag", 5 * time.Minute, false},
		{"uncordoned clone", 5 * time.Minute, false},
		{"denied", 5 * time.Minute, false},
		{"aborted", 5 * time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				posts, reads := 0, 0
				start := time.Now()
				aborted := make(chan struct{})
				client := &mock.FlapsClient{
					LaunchFunc: func(ctx context.Context, _ string, _ fly.LaunchMachineInput) (*fly.Machine, error) {
						posts++
						if tc.name == "late after local deadline" {
							<-ctx.Done()
							start = time.Now()
							return nil, ctx.Err()
						}

						return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusRequestTimeout, OriginalError: errors.New("timeout")}
					},
					ListFunc: func(_ context.Context, app, _ string) ([]*fly.Machine, error) {
						require.Equal(t, "app", app)
						reads++
						switch tc.name {
						case "denied":
							return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusForbidden, OriginalError: errors.New("denied")}
						case "aborted":
							close(aborted)
						}
						if time.Since(start) < 43*time.Second {
							return nil, nil
						}
						cfg := &fly.MachineConfig{Metadata: map[string]string{flyctlBGLaunchIDMetadataKey: "launch"}}
						found := []*fly.Machine{{ID: "green", Version: "v1", LeaseNonce: "other", Cordoned: tc.name != "uncordoned clone", Config: cfg}}
						if tc.name == "duplicate tag" {
							found = append(found, &fly.Machine{ID: "other", Config: cfg})
						}

						return found, nil
					},
				}
				bg := &blueGreen{app: &flaps.App{Name: "app"}, flaps: client, timeout: tc.timeout, aborted: aborted,
					launchRetryAttempts: 3, launchLookupDelay: 500 * time.Millisecond, launchRetryDelay: 500 * time.Millisecond}
				m, err := bg.launchGreenMachineWithRetry(t.Context(), &fly.LaunchMachineInput{}, "launch")
				require.Equal(t, 1, posts)
				require.LessOrEqual(t, time.Since(start), min(tc.timeout, time.Minute))
				if tc.want {
					require.NoError(t, err)
					require.Equal(t, "green", m.ID)
					require.Empty(t, m.LeaseNonce)
				} else {
					require.Error(t, err)
					require.Nil(t, m)
				}
				if tc.name == "denied" || tc.name == "aborted" {
					require.Equal(t, 1, reads)
				}
			})
		})
	}
}

func TestGreenLaunchOtherAmbiguousResponseKeepsLookupBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		posts, reads := 0, 0
		client := &mock.FlapsClient{
			LaunchFunc: func(context.Context, string, fly.LaunchMachineInput) (*fly.Machine, error) {
				posts++
				return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusServiceUnavailable, OriginalError: errors.New("unavailable")}
			},
			ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
				reads++
				if reads == 1 {
					return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusForbidden, OriginalError: errors.New("denied")}
				}
				return []*fly.Machine{{ID: "green", Config: &fly.MachineConfig{Metadata: map[string]string{flyctlBGLaunchIDMetadataKey: "launch"}}}}, nil
			},
		}
		io, _, _, _ := iostreams.Test()
		bg := &blueGreen{app: &flaps.App{Name: "app"}, flaps: client, io: io, aborted: make(chan struct{}),
			timeout: 5 * time.Minute, launchRetryAttempts: 3, launchLookupDelay: 500 * time.Millisecond, launchRetryDelay: 500 * time.Millisecond}
		machine, err := bg.launchGreenMachineWithRetry(t.Context(), &fly.LaunchMachineInput{}, "launch")
		require.NoError(t, err)
		require.Equal(t, "green", machine.ID)
		require.Equal(t, 1, posts)
		require.Equal(t, 2, reads)
	})
}

func TestNew(t *testing.T) {
	strategy := BlueGreenStrategy(&machineDeployment{}, nil)
	assert.False(t, strategy.isAborted())
}

func TestPrintBlueInspection(t *testing.T) {
	strategy := newBlueGreenStrategy(&mockFlapsClient{}, 2)
	strategy.appConfig.AppName = "test-app"
	var out bytes.Buffer
	strategy.io.ErrOut = &out

	strategy.printBlueInspection(nil)

	assert.Contains(t, out.String(), "Blue machines may still need cleanup")
	assert.Contains(t, out.String(), "fly machine status -a test-app 1")
	assert.Contains(t, out.String(), "fly machine status -a test-app 2")
	assert.NotContains(t, out.String(), "destroy")
}

func newBlueGreenStrategy(client flapsutil.FlapsClient, numberOfExistingMachines int) *blueGreen {
	var machines []*machineUpdateEntry
	ios, _, _, _ := iostreams.Test()
	// Concurrent rollout workers share this stream. Output tests install their own writer.
	ios.ErrOut = io.Discard

	// testImageRef is a stable ImageRef used by test helpers. All machines in
	// a test share the same image so DetectMultipleImageVersions passes without
	// needing to exercise the image-check logic in every test.
	testImageRef := fly.MachineImageRef{Repository: "test-app", Tag: "test"}
	for i := range numberOfExistingMachines {
		machines = append(machines, &machineUpdateEntry{
			leasableMachine: machine.NewLeasableMachine(client, ios, "", &fly.Machine{
				ID:         fmt.Sprintf("%x", i+1),
				ImageRef:   testImageRef,
				HostStatus: fly.HostStatusOk,
			}, false),
			launchInput: &fly.LaunchMachineInput{
				Config: &fly.MachineConfig{
					Metadata: map[string]string{},
					Checks: map[string]fly.MachineCheck{
						"check1": {},
					},
				},
				MinSecretsVersion: nil,
			},
		})
	}
	strategy := &blueGreen{
		flaps:           client,
		maxConcurrent:   10,
		appConfig:       &appconfig.Config{},
		io:              ios,
		colorize:        ios.ColorScheme(),
		clearLinesAbove: func(int) {}, // no-op; avoids nil-panic in render loop
		timeout:         5 * time.Second,
		blueMachines:    machines,
		app:             &flaps.App{Name: "test-app"},
	}
	strategy.initialize()

	// Don't have to wait during tests.
	strategy.waitBeforeStop = 0
	strategy.waitBeforeCordon = 0
	strategy.uncordonRetryDelay = 0
	strategy.tagRetryDelay = 0
	strategy.launchRetryDelay = 0
	strategy.launchLookupDelay = 0
	strategy.imageRefRetryDelay = 0
	strategy.teardownRetryDelay = 0

	return strategy
}

func TestBlueGreenStartWaitWithSkippedMachine(t *testing.T) {
	recorder := recordReadinessSpans(t)
	// Put the skipped Machine last so earlier workers can finish during the loop.
	const count = 64
	client := &mock.FlapsClient{}
	bg := newBlueGreenStrategy(client, count)
	t.Cleanup(bg.ctrlcHook.Done)
	bg.greenMachines = bg.blueMachines
	skipped := bg.greenMachines[count-1]
	skipped.launchInput.SkipLaunch = true

	var waits atomic.Int32
	client.WaitFunc = func(_ context.Context, _, id string, _ ...flaps.WaitOption) error {
		assert.NotEqual(t, skipped.leasableMachine.Machine().ID, id)
		waits.Add(1)

		return nil
	}

	ctx := flapsutil.NewContextWithClient(t.Context(), client)
	require.NoError(t, bg.WaitForGreenMachinesToBeStarted(ctx))
	require.Equal(t, int32(count-1), waits.Load())
	for _, span := range recorder.Ended() {
		if span.Name() == "green_machines_start_wait" {
			require.Contains(t, span.Attributes(), attribute.Int("bluegreen.wait.skipped", 1))
			require.Contains(t, span.Attributes(), attribute.Int("bluegreen.wait.pending", 0))

			return
		}
	}
	t.Fatal("no start wait span")
}

func TestBlueGreenHealthRead(t *testing.T) {
	missing := fmt.Errorf("get machine: %w", &flaps.FlapsError{
		ResponseStatusCode: http.StatusNotFound,
		OriginalError:      errors.New("lookup missed"),
	})
	forbidden := &flaps.FlapsError{ResponseStatusCode: http.StatusForbidden, OriginalError: errors.New("forbidden")}
	type healthRead struct {
		err             error
		status          fly.ConsulCheckStatus
		waitForDeadline bool
	}
	miss := healthRead{err: missing}
	for _, tc := range []struct {
		name          string
		reads         []healthRead
		timeout       time.Duration
		parentTimeout time.Duration
		cancelAfter   time.Duration
		wantErr       error
		wantMissing   bool
	}{
		{name: "404 then unchecked then critical then passing", reads: []healthRead{miss, {}, {status: fly.Critical}, {status: fly.Passing}}, timeout: 535 * time.Millisecond},
		{name: "persistent 404", reads: []healthRead{miss, miss, miss}, wantErr: missing, wantMissing: true},
		{name: "health deadline during retry delay", reads: []healthRead{miss}, timeout: 250 * time.Millisecond, wantErr: ErrWaitTimeout, wantMissing: true},
		{name: "caller deadline during retry delay", reads: []healthRead{miss}, parentTimeout: 250 * time.Millisecond, wantErr: context.DeadlineExceeded, wantMissing: true},
		{name: "health deadline during retry GET", reads: []healthRead{miss, {waitForDeadline: true, status: fly.Passing}}, timeout: time.Second, wantErr: ErrWaitTimeout, wantMissing: true},
		{name: "canceled during retry delay", reads: []healthRead{miss}, cancelAfter: 50 * time.Millisecond, wantErr: context.Canceled},
		{name: "forbidden", reads: []healthRead{{err: forbidden}}, wantErr: forbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &mockFlapsClient{nextMachineID: 0xa0, leases: map[string]struct{}{"a1": {}}}
			bg := newBlueGreenStrategy(client, 1)
			t.Cleanup(bg.ctrlcHook.Done)
			if tc.timeout != 0 {
				bg.timeout = tc.timeout
			}

			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(flapsutil.NewContextWithClient(t.Context(), client))
				defer cancel()
				if tc.parentTimeout != 0 {
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, tc.parentTimeout)
					defer stop()
				}
				var calls atomic.Int32
				client.GetFunc = func(readCtx context.Context, appName, id string) (*fly.Machine, error) {
					i := int(calls.Add(1)) - 1
					if appName != "test-app" || id != "a1" || i >= len(tc.reads) {
						return nil, fmt.Errorf("unexpected GET %s/%s (call %d)", appName, id, i+1)
					}
					if tc.cancelAfter != 0 {
						time.AfterFunc(tc.cancelAfter, cancel)
					}
					read := tc.reads[i]
					if read.waitForDeadline {
						<-readCtx.Done()
					}
					if read.err != nil {
						return nil, read.err
					}
					m := &fly.Machine{ID: id}
					if read.status != "" {
						m.Checks = []*fly.MachineCheckStatus{{Name: "check1", Status: read.status}}
					}

					return m, nil
				}
				require.NoError(t, bg.CreateGreenMachines(ctx))
				err := bg.WaitForGreenMachinesToBeHealthy(ctx)
				require.EqualValues(t, len(tc.reads), calls.Load())
				if tc.wantErr == nil {
					require.NoError(t, err)
					return
				}
				require.ErrorIs(t, err, tc.wantErr)
				if tc.wantMissing {
					require.ErrorIs(t, err, missing)
					require.ErrorContains(t, err, "a1")
					require.ErrorContains(t, err, "lookup missed")
				}
			})
		})
	}
}

func TestAllMachinesHealthyNeedsEveryCheckPassing(t *testing.T) {
	status := func(checks ...fly.ConsulCheckStatus) *fly.HealthCheckStatus {
		m := &fly.Machine{}
		for i, s := range checks {
			m.Checks = append(m.Checks, &fly.MachineCheckStatus{Name: fmt.Sprintf("check%d", i+1), Status: s})
		}

		return m.AllHealthChecks()
	}
	for _, tc := range []struct {
		name   string
		states map[string]*fly.HealthCheckStatus
		want   bool
	}{
		{name: "every check passing", states: map[string]*fly.HealthCheckStatus{"a1": status(fly.Passing, fly.Passing), "a2": status(fly.Passing)}, want: true},
		{name: "one of two checks critical", states: map[string]*fly.HealthCheckStatus{"a1": status(fly.Passing, fly.Critical)}},
		{name: "one of two checks warning", states: map[string]*fly.HealthCheckStatus{"a1": status(fly.Warning, fly.Passing)}},
		{name: "one green machine still failing", states: map[string]*fly.HealthCheckStatus{"a1": status(fly.Passing, fly.Passing), "a2": status(fly.Critical, fly.Passing)}},
		{name: "no results yet", states: map[string]*fly.HealthCheckStatus{"a1": {}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bg := &blueGreen{}
			require.Equal(t, tc.want, bg.allMachinesHealthy(&greenHealthResults{checks: tc.states}))
		})
	}
}

func TestDeploy(t *testing.T) {
	flapsClient := &mockFlapsClient{}

	ctx := context.Background()

	// Some functions take a client from the context.
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)

	// Happy cases
	t.Run("replace 1 machine", func(t *testing.T) {
		flapsClient.breakLaunch = false
		strategy := newBlueGreenStrategy(flapsClient, 1)

		err := strategy.Deploy(ctx)
		assert.NoError(t, err)
	})
	t.Run("replace 10 machine", func(t *testing.T) {
		flapsClient.breakLaunch = false
		strategy := newBlueGreenStrategy(flapsClient, 10)

		err := strategy.Deploy(ctx)
		assert.NoError(t, err)
	})

	// Error cases
	t.Run("no existing machines", func(t *testing.T) {
		strategy := newBlueGreenStrategy(flapsClient, 0)

		err := strategy.Deploy(ctx)
		assert.ErrorContains(t, err, "found multiple image versions")
	})
	t.Run("failed to launch machines", func(t *testing.T) {
		flapsClient.breakLaunch = true
		strategy := newBlueGreenStrategy(flapsClient, 1)

		err := strategy.Deploy(ctx)
		assert.ErrorContains(t, err, "failed to create green machines")
	})

	// A blue machine on a non-ok host must not block the deploy at any stage:
	// it is skipped by the image check and the cordon/stop/wait teardown, and
	// force-destroyed at the end through the flaps API (kill=true, no lease
	// nonce — the same call as `fly machine destroy --force`).
	t.Run("non-ok blue machine is skipped and force-destroyed", func(t *testing.T) {
		client := &mockFlapsClient{}
		ctx := flapsutil.NewContextWithClient(context.Background(), client)
		strategy := newBlueGreenStrategy(client, 2)
		unreachable := strategy.blueMachines[1].leasableMachine.Machine()
		unreachable.HostStatus = fly.HostStatusUnreachable
		unreachable.ImageRef = fly.MachineImageRef{}

		err := strategy.Deploy(ctx)
		assert.NoError(t, err)

		client.mu.Lock()
		calls := client.destroyCalls
		client.mu.Unlock()

		destroyed := false
		for _, c := range calls {
			if c.input.ID != unreachable.ID {
				continue
			}
			destroyed = true
			assert.True(t, c.input.Kill, "non-ok machine must be force-destroyed (kill=true)")
			assert.Empty(t, c.nonce, "no lease nonce must be sent when destroying a machine on a non-ok host")
		}
		assert.True(t, destroyed, "the non-ok blue machine must be destroyed via the flaps API")
	})
}

func TestBlueGreenCheckpointDuringProxyWait(t *testing.T) {
	for _, tc := range []struct {
		name       string
		tagDelay   time.Duration
		tagFails   bool
		wantCordon time.Duration
	}{
		{"short checkpoint", 4 * time.Second, false, 10 * time.Second},
		{"slow checkpoint", 12 * time.Second, false, 12 * time.Second},
		{"failed tag", 4 * time.Second, true, 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Blue Machines 1 and 2 are replaced by 3 and 4.
			base := &mockFlapsClient{nextMachineID: 2, leases: map[string]struct{}{"3": {}, "4": {}}}
			client := &mock.FlapsClient{
				LaunchFunc: base.Launch, ReleaseLeaseFunc: base.ReleaseLease,
				WaitFunc: base.Wait, DestroyFunc: base.Destroy,
			}
			bg := newBlueGreenStrategy(client, 2)
			bg.waitBeforeCordon = 10 * time.Second
			bg.waitBeforeStop = 10 * time.Second
			synctest.Test(t, func(t *testing.T) {
				bg.aborted = make(chan struct{})
				var ready, cordoned time.Time
				client.UncordonFunc = func(_ context.Context, _, id, _ string) error {
					if id == "4" {
						time.Sleep(3 * time.Second)
						ready = time.Now()
					}

					return nil
				}
				client.SetMetadataFunc = func(_ context.Context, _, id, _, _ string) error {
					if id == "2" {
						time.Sleep(tc.tagDelay)
						if tc.tagFails {
							return errors.New("tag failed")
						}
					}

					return nil
				}
				client.GetFunc = func(ctx context.Context, app, id string) (*fly.Machine, error) {
					if id == "1" || id == "2" {
						assert.Equal(t, tc.wantCordon, time.Since(ready), "refresh blue host status")
					}

					return base.Get(ctx, app, id)
				}
				client.CordonFunc = func(ctx context.Context, app, id, nonce string) error {
					assert.Equal(t, tc.wantCordon, time.Since(ready), "cordon blue")
					if id == "2" {
						time.Sleep(2 * time.Second)
						cordoned = time.Now()
					}

					return base.Cordon(ctx, app, id, nonce)
				}
				client.StopFunc = func(ctx context.Context, app string, in fly.StopMachineInput, nonce string) error {
					assert.Equal(t, 10*time.Second, time.Since(cordoned), "stop blue")

					return base.Stop(ctx, app, in, nonce)
				}

				require.NoError(t, bg.Deploy(flapsutil.NewContextWithClient(t.Context(), client)))
				require.ElementsMatch(t, []string{"1", "2"}, base.stopped)
			})
		})
	}
}

// Teardown re-reads each blue Machine's host status instead of trusting the
// list from the start of the deploy (superfly/flyctl#6279).
func TestTeardownUsesCurrentHostStatus(t *testing.T) {
	for _, tc := range []struct {
		name          string
		listed, fresh fly.HostStatus
		getErr        bool
		noLease       bool
		wantTeardown  bool // cordoned and stopped through the normal path
	}{
		{name: "down at list time, back by teardown", listed: fly.HostStatusUnreachable, fresh: fly.HostStatusOk, wantTeardown: true},
		{name: "ok at list time, down by teardown", listed: fly.HostStatusOk, fresh: fly.HostStatusUnreachable},
		{name: "read fails keeps listed down", listed: fly.HostStatusUnreachable, getErr: true},
		{name: "read fails keeps listed ok", listed: fly.HostStatusOk, getErr: true, wantTeardown: true},
		{name: "back by teardown without a lease", listed: fly.HostStatusUnreachable, fresh: fly.HostStatusOk, noLease: true, wantTeardown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &mockFlapsClient{enforceLeases: true}
			ctx := flapsutil.NewContextWithClient(context.Background(), client)
			bg := newBlueGreenStrategy(client, 2)
			blue := bg.blueMachines[1]
			m := blue.leasableMachine.Machine()
			m.HostStatus = tc.listed
			if !tc.noLease {
				require.NoError(t, blue.leasableMachine.AcquireLease(ctx, time.Minute))
			}
			bg.greenMachines = machineUpdateEntries{}
			client.GetFunc = func(_ context.Context, _, id string) (*fly.Machine, error) {
				if id != m.ID {
					return &fly.Machine{ID: id, HostStatus: fly.HostStatusOk}, nil
				}
				if tc.getErr {
					return nil, errors.New("flaps unavailable")
				}

				return &fly.Machine{ID: id, HostStatus: tc.fresh}, nil
			}

			require.NoError(t, bg.tearDownBlueMachines(ctx, 0))

			client.mu.Lock()
			defer client.mu.Unlock()
			require.Equal(t, tc.wantTeardown, slices.Contains(client.cordoned, m.ID), "cordoned")
			require.Equal(t, tc.wantTeardown, slices.Contains(client.stopped, m.ID), "stopped")
			var nonces []string
			for _, c := range client.destroyCalls {
				if c.input.ID == m.ID {
					nonces = append(nonces, c.nonce)
				}
			}
			// The deploy holds this Machine's lease, so the destroy uses it
			// whatever the host status (superfly/flyctl#6276).
			require.Len(t, nonces, 1)
			// With no lease held, flaps takes the calls without a nonce.
			require.Equal(t, !tc.noLease, nonces[0] != "", "destroyed with lease nonce")
		})
	}
}

// The deploy leases every listed Machine, including one whose host looked
// down when the list was taken. Flaps refuses a destroy without that lease's
// nonce, so the destroy has to use it (superfly/flyctl#6276).
func TestDeployDestroysLeasedMachineListedOnNonOkHost(t *testing.T) {
	client := &mockFlapsClient{enforceLeases: true}
	ctx := flapsutil.NewContextWithClient(context.Background(), client)
	bg := newBlueGreenStrategy(client, 2)
	stale := bg.blueMachines[1].leasableMachine.Machine()
	stale.HostStatus = fly.HostStatusUnreachable
	stale.ImageRef = fly.MachineImageRef{}
	for _, entry := range bg.blueMachines {
		entry.launchInput.ID = entry.leasableMachine.Machine().ID
		require.NoError(t, entry.leasableMachine.AcquireLease(ctx, time.Minute))
	}

	require.NoError(t, bg.Deploy(ctx))
	require.Empty(t, bg.hangingBlueMachines)

	client.mu.Lock()
	defer client.mu.Unlock()
	var nonces []string
	for _, c := range client.destroyCalls {
		if c.input.ID == stale.ID {
			nonces = append(nonces, c.nonce)
		}
	}
	require.Equal(t, []string{fmt.Sprintf("%x-lease", stale.ID)}, nonces)
}

func TestDestroyBlueMachinesStopsRefreshAfterFallbackOrNotFound(t *testing.T) {
	for _, tc := range []string{"not found", "force destroy"} {
		t.Run(tc, func(t *testing.T) {
			client := &mock.FlapsClient{
				GetFunc: func(_ context.Context, _, id string) (*fly.Machine, error) {
					return &fly.Machine{ID: id, Version: "v1", State: fly.MachineStateDestroyed}, nil
				},
				DestroyFunc: func(_ context.Context, _ string, _ fly.RemoveMachineInput, nonce string) error {
					if tc == "not found" {
						return &flaps.FlapsError{ResponseStatusCode: http.StatusNotFound, OriginalError: errors.New("machine not found")}
					}
					if nonce != "" {
						return &flaps.FlapsError{ResponseStatusCode: http.StatusConflict, OriginalError: errors.New("stale nonce")}
					}

					return nil
				},
				ReleaseLeaseFunc: func(context.Context, string, string, string) error {
					return errors.New("unexpected lease release for a destroyed Machine")
				},
			}
			bg := newBlueGreenStrategy(client, 1)
			defer bg.ctrlcHook.Done()
			m := bg.blueMachines[0].leasableMachine.Machine()
			m.LeaseNonce, m.Version = "original", "v1"
			if tc == "force destroy" {
				m.HostStatus = fly.HostStatusUnreachable
			}
			lm := machine.NewLeasableMachine(client, bg.io, bg.app.Name, m, false)
			bg.blueMachines[0].leasableMachine = lm
			synctest.Test(t, func(t *testing.T) {
				started := make(chan context.Context)
				client.RefreshLeaseFunc = func(ctx context.Context, _, _ string, _ *int, _ string) (*fly.MachineLease, error) {
					started <- ctx
					<-ctx.Done()

					return nil, ctx.Err()
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				lm.StartBackgroundLeaseRefresh(ctx, time.Minute, time.Second)
				refresh := <-started
				require.NoError(t, bg.DestroyBlueMachines(ctx))
				require.ErrorIs(t, refresh.Err(), context.Canceled)
				require.NoError(t, lm.ReleaseLease(ctx))
				require.False(t, lm.HasLease())
			})
		})
	}
}

// A lease nonce that flaps refuses on a non-ok host falls back to the
// unleased force destroy.
func TestDestroyBlueMachinesFallsBackWithoutRejectedLease(t *testing.T) {
	client := &mockFlapsClient{}
	ctx := flapsutil.NewContextWithClient(context.Background(), client)
	bg := newBlueGreenStrategy(client, 1)
	m := bg.blueMachines[0].leasableMachine.Machine()
	m.HostStatus = fly.HostStatusUnreachable
	bg.blueMachines[0].launchInput.ID = m.ID
	require.NoError(t, bg.blueMachines[0].leasableMachine.AcquireLease(ctx, time.Minute))
	calls := 0
	client.destroyFunc = func(string) error {
		calls++
		if calls == 1 {
			return &flaps.FlapsError{ResponseStatusCode: http.StatusConflict, OriginalError: errors.New("stale nonce")}
		}

		return nil
	}

	require.NoError(t, bg.DestroyBlueMachines(ctx))
	require.Len(t, client.destroyCalls, 2)
	require.NotEmpty(t, client.destroyCalls[0].nonce)
	require.Empty(t, client.destroyCalls[1].nonce)
}

// A transient error on the leased destroy is retried with the lease, not
// replaced by an unleased destroy that flaps refuses while the lease is held.
func TestDestroyBlueMachinesRetriesTransientLeasedFailure(t *testing.T) {
	client := &mockFlapsClient{enforceLeases: true, destroyTransientFailures: 1}
	ctx := flapsutil.NewContextWithClient(context.Background(), client)
	bg := newBlueGreenStrategy(client, 1)
	m := bg.blueMachines[0].leasableMachine.Machine()
	m.HostStatus = fly.HostStatusUnreachable
	bg.blueMachines[0].launchInput.ID = m.ID
	require.NoError(t, bg.blueMachines[0].leasableMachine.AcquireLease(ctx, time.Minute))

	require.NoError(t, bg.DestroyBlueMachines(ctx))
	require.Empty(t, bg.hangingBlueMachines)
	require.Len(t, client.destroyCalls, 2)
	for _, c := range client.destroyCalls {
		require.NotEmpty(t, c.nonce, "every attempt must carry the lease")
	}
}

// A blue Machine left running must fail the deploy, so the failure shows on
// the deploy that caused it and not on the next one.
func TestDeployFailsWhenBlueMachineIsNotDestroyed(t *testing.T) {
	client := &mockFlapsClient{}
	ctx := flapsutil.NewContextWithClient(context.Background(), client)
	bg := newBlueGreenStrategy(client, 2)
	for _, entry := range bg.blueMachines {
		entry.launchInput.ID = entry.leasableMachine.Machine().ID
	}
	client.destroyFunc = func(id string) error {
		if id == "2" {
			return &flaps.FlapsError{ResponseStatusCode: http.StatusConflict, OriginalError: errors.New("lease currently held")}
		}

		return nil
	}

	err := bg.Deploy(ctx)
	require.ErrorIs(t, err, ErrDestroyBlueMachines)
	require.ErrorContains(t, err, "1 blue machine(s) were not destroyed: 2")
	require.Equal(t, []string{"2"}, bg.hangingBlueMachines)
	// The new Machines are serving, so rollback must leave them alone.
	launched := len(client.launchInputs)
	require.NoError(t, bg.Rollback(ctx, err))
	require.Len(t, client.launchInputs, launched)
	for _, c := range client.destroyCalls {
		require.Contains(t, []string{"1", "2"}, c.input.ID)
	}
}

// Ctrl+C stops the host status re-reads instead of waiting out each one.
func TestRefreshBlueHostStatusStopsOnAbort(t *testing.T) {
	client := &mockFlapsClient{}
	bg := newBlueGreenStrategy(client, 20)
	t.Cleanup(bg.ctrlcHook.Done)
	bg.maxConcurrent = 1
	bg.hostStatusTimeout = 10 * time.Second
	bg.aborted = make(chan struct{})
	var gets atomic.Int32
	client.GetFunc = func(ctx context.Context, _, _ string) (*fly.Machine, error) {
		gets.Add(1)
		<-ctx.Done()

		return nil, ctx.Err()
	}
	start := time.Now()
	time.AfterFunc(50*time.Millisecond, func() { close(bg.aborted) })

	bg.refreshBlueHostStatus(context.Background())

	require.Less(t, time.Since(start), 2*time.Second)
	require.EqualValues(t, 1, gets.Load())
}

func TestBlueGreenCleanupLookupFailure(t *testing.T) {
	for _, lookupErr := range []error{
		context.DeadlineExceeded,
		&flaps.FlapsError{ResponseStatusCode: http.StatusServiceUnavailable, OriginalError: errors.New("service unavailable")},
	} {
		t.Run(lookupErr.Error(), func(t *testing.T) {
			client := &mockFlapsClient{GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
				return nil, lookupErr
			}}
			bg := newStrategyWithImages(client, fly.MachineImageRef{Tag: "old"}, fly.MachineImageRef{Tag: "new"})
			t.Cleanup(bg.ctrlcHook.Done)
			bg.blueMachines[0].leasableMachine.Machine().Config.Metadata[fly.MachineConfigMetadataKeyFlyctlBGTag] = safeToDestroyValue
			for _, entry := range bg.blueMachines {
				require.NoError(t, entry.leasableMachine.AcquireLease(t.Context(), time.Minute))
			}

			md := &machineDeployment{app: bg.app, io: bg.io, flapsClient: client, colorize: bg.colorize}
			err := md.updateUsingBlueGreenStrategy(t.Context(), bg.blueMachines)
			require.ErrorIs(t, err, lookupErr)
			require.ErrorIs(t, err, ErrResumeCleanup)
			require.False(t, flyerr.IsExpected(err))
			require.Empty(t, client.destroyCalls)
			require.Empty(t, client.launchInputs)
		})
	}
}

func TestDeployResumesPreviousCleanup(t *testing.T) {
	const tag = fly.MachineConfigMetadataKeyFlyctlBGTag
	for _, tc := range []struct {
		name                    string
		images, tags            []string
		failDestroy, failLaunch bool
		cordonedSurvivor        bool
		unreachableSurvivor     bool
		skipLeases              bool
		wantErr                 error
		destroys                []string
		launches                int
	}{
		{name: "marked old image", images: []string{"old", "new"}, tags: []string{safeToDestroyValue, "123"}, destroys: []string{"1", "2"}, launches: 1},
		{name: "untagged mixed images", images: []string{"old", "new"}, tags: []string{"", ""}, wantErr: ErrMultipleImageVersions},
		{name: "numeric tags", images: []string{"old", "new"}, tags: []string{"122", "123"}, wantErr: ErrMultipleImageVersions},
		{name: "partially marked old image", images: []string{"old", "old", "new"}, tags: []string{safeToDestroyValue, "", "123"}, wantErr: ErrMultipleImageVersions},
		{name: "two marked images", images: []string{"old-a", "old-b", "new"}, tags: []string{safeToDestroyValue, safeToDestroyValue, "123"}, wantErr: ErrMultipleImageVersions},
		{name: "sole marked cohort", images: []string{"old"}, tags: []string{safeToDestroyValue}, failLaunch: true, wantErr: ErrCreateGreenMachine},
		{name: "only survivor cordoned", images: []string{"old", "new"}, tags: []string{safeToDestroyValue, "123"}, cordonedSurvivor: true, wantErr: ErrMultipleImageVersions},
		{name: "survivor unreachable", images: []string{"old", "new"}, tags: []string{safeToDestroyValue, "123"}, unreachableSurvivor: true, failLaunch: true, wantErr: ErrCreateGreenMachine},
		{name: "without leases", images: []string{"old", "new"}, tags: []string{safeToDestroyValue, "123"}, skipLeases: true, wantErr: ErrMultipleImageVersions},
		{name: "cleanup fails", images: []string{"old", "new"}, tags: []string{safeToDestroyValue, "123"}, failDestroy: true, wantErr: ErrResumeCleanup, destroys: []string{"1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &mockFlapsClient{breakDestroy: tc.failDestroy, breakLaunch: tc.failLaunch}
			bg := newBlueGreenStrategy(client, len(tc.images))
			ctx := flapsutil.NewContextWithClient(context.Background(), client)
			for i, entry := range bg.blueMachines {
				m := entry.leasableMachine.Machine()
				m.ImageRef.Tag = tc.images[i]
				m.Cordoned = tc.cordonedSurvivor && i == 1
				if tc.unreachableSurvivor && i == 1 {
					m.HostStatus = fly.HostStatusUnreachable
				}
				m.Config = &fly.MachineConfig{Metadata: map[string]string{tag: tc.tags[i]}}
				entry.launchInput.ID = m.ID
				if !tc.skipLeases {
					require.NoError(t, entry.leasableMachine.AcquireLease(ctx, time.Minute))
				}
			}
			client.GetFunc = func(_ context.Context, _, id string) (*fly.Machine, error) {
				for _, entry := range bg.blueMachines {
					if entry.leasableMachine.Machine().ID == id {
						return entry.leasableMachine.Machine(), nil
					}
				}

				return &fly.Machine{ID: id, Checks: []*fly.MachineCheckStatus{{Name: "check1", Status: fly.Passing}}}, nil
			}
			err := bg.Deploy(ctx)
			require.ErrorIs(t, err, tc.wantErr)
			var destroyed []string
			for _, call := range client.destroyCalls {
				destroyed = append(destroyed, call.input.ID)
			}
			require.Equal(t, tc.destroys, destroyed)
			require.Len(t, client.launchInputs, tc.launches)
			if tc.name == "marked old image" {
				require.Equal(t, []string{"destroy:1", "launch:2", "destroy:2"}, client.operationLog)
			}
		})
	}
}

func TestResumePreviousCleanupSkipsGetsWithoutListedCandidate(t *testing.T) {
	client := &mockFlapsClient{}
	bg := newBlueGreenStrategy(client, 20)
	gets := 0
	client.GetFunc = func(context.Context, string, string) (*fly.Machine, error) {
		gets++

		return nil, errors.New("unexpected Get")
	}

	require.NoError(t, bg.resumePreviousCleanup(context.Background()))
	require.Zero(t, gets)
}

func TestDeployDoesNotResumeCleanupFromStaleMetadata(t *testing.T) {
	client := &mockFlapsClient{}
	bg := newBlueGreenStrategy(client, 2)
	ctx := flapsutil.NewContextWithClient(context.Background(), client)
	for i, entry := range bg.blueMachines {
		m := entry.leasableMachine.Machine()
		m.ImageRef.Tag = []string{"old", "new"}[i]
		m.Config = &fly.MachineConfig{Metadata: map[string]string{}}
		entry.launchInput.ID = m.ID
		require.NoError(t, entry.leasableMachine.AcquireLease(ctx, time.Minute))
	}
	bg.blueMachines[0].leasableMachine.Machine().Config.Metadata[fly.MachineConfigMetadataKeyFlyctlBGTag] = safeToDestroyValue
	client.GetFunc = func(_ context.Context, _, id string) (*fly.Machine, error) {
		for _, entry := range bg.blueMachines {
			if entry.leasableMachine.Machine().ID == id {
				current := *entry.leasableMachine.Machine()
				current.Config = machine.CloneConfig(current.Config)
				delete(current.Config.Metadata, fly.MachineConfigMetadataKeyFlyctlBGTag)
				return &current, nil
			}
		}

		return nil, errors.New("machine not found")
	}

	err := bg.Deploy(ctx)

	require.ErrorIs(t, err, ErrMultipleImageVersions)
	require.True(t, flyerr.IsExpected(err))
	require.Empty(t, client.destroyCalls)
	require.Empty(t, client.launchInputs)
}

func TestMarkGreenMachinesAsReadyForTrafficRetries(t *testing.T) {
	ios := blueGreenTestStreams()

	// makeStrategyWithGreenMachines builds a blueGreen with pre-populated green
	// machines, letting us test MarkGreenMachinesAsReadyForTraffic in isolation
	// without running the full deploy pipeline.
	makeStrategyWithGreenMachines := func(client *mockFlapsClient, greenCount int) *blueGreen {
		bg := newBlueGreenStrategy(client, 0)
		for i := range greenCount {
			bg.greenMachines = append(bg.greenMachines, &machineUpdateEntry{
				leasableMachine: machine.NewLeasableMachine(client, ios, "test-app", &fly.Machine{ID: fmt.Sprintf("green-%d", i+1)}, false),
				launchInput:     &fly.LaunchMachineInput{},
			})
		}

		return bg
	}

	ctx := context.Background()

	t.Run("succeeds immediately when no errors occur", func(t *testing.T) {
		client := &mockFlapsClient{}
		bg := makeStrategyWithGreenMachines(client, 3)

		err := bg.MarkGreenMachinesAsReadyForTraffic(ctx)
		assert.NoError(t, err)
	})

	t.Run("succeeds after transient uncordon failures are retried", func(t *testing.T) {
		client := &mockFlapsClient{uncordonTransientFailures: 2}
		bg := makeStrategyWithGreenMachines(client, 1)

		err := bg.MarkGreenMachinesAsReadyForTraffic(ctx)
		assert.NoError(t, err)

		client.mu.Lock()
		remaining := client.uncordonTransientFailures
		client.mu.Unlock()
		assert.Equal(t, 0, remaining, "all transient failures should have been consumed by retries")
	})

	t.Run("fails after all retry attempts are exhausted", func(t *testing.T) {
		client := &mockFlapsClient{breakUncordon: true}
		bg := makeStrategyWithGreenMachines(client, 1)
		bg.uncordonRetryAttempts = 3

		err := bg.MarkGreenMachinesAsReadyForTraffic(ctx)
		assert.ErrorContains(t, err, "failed to uncordon")
	})
}

func FuzzDeploy(f *testing.F) {
	flapsClient := &mockFlapsClient{}

	ctx := context.Background()

	// Some functions take a client from the context.
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)

	f.Add(20, false, false, false, false)

	f.Fuzz(func(t *testing.T, numberOfExistingMachines int, breakLaunch bool, breakWait bool, breakUncordon bool, breakSetMetadata bool) {
		strategy := newBlueGreenStrategy(flapsClient, numberOfExistingMachines)
		flapsClient.breakLaunch = breakLaunch
		flapsClient.breakWait = breakWait
		flapsClient.breakUncordon = breakUncordon
		flapsClient.breakSetMetadata = breakSetMetadata

		// At least, Deploy must not panic.
		strategy.Deploy(ctx)
	})
}

// ---------------------------------------------------------------------------
// Tests for the SkipLaunch / health-check fixes
// ---------------------------------------------------------------------------

// TestMachineHasConfiguredChecks verifies the helper that decides whether a
// machine config carries any health-check definitions.
func TestMachineHasConfiguredChecks(t *testing.T) {
	t.Run("no checks at all", func(t *testing.T) {
		cfg := &fly.MachineConfig{}
		assert.False(t, machineHasConfiguredChecks(cfg))
	})

	t.Run("top-level check", func(t *testing.T) {
		cfg := &fly.MachineConfig{
			Checks: map[string]fly.MachineCheck{"alive": {}},
		}
		assert.True(t, machineHasConfiguredChecks(cfg))
	})

	t.Run("service-level check only", func(t *testing.T) {
		cfg := &fly.MachineConfig{
			Services: []fly.MachineService{
				{Checks: []fly.MachineServiceCheck{{}}},
			},
		}
		assert.True(t, machineHasConfiguredChecks(cfg))
	})

	t.Run("service with no checks", func(t *testing.T) {
		cfg := &fly.MachineConfig{
			Services: []fly.MachineService{
				{Checks: nil},
			},
		}
		assert.False(t, machineHasConfiguredChecks(cfg))
	})
}

// newBlueGreenStrategyWithState is like newBlueGreenStrategy but lets the
// caller specify the state of each blue machine and its SkipLaunch value.
// This is used to simulate machines that have been auto-stopped.
func newBlueGreenStrategyWithState(client flapsutil.FlapsClient, machineState string, skipLaunch bool) *blueGreen {
	ios := blueGreenTestStreams()

	testImageRef := fly.MachineImageRef{Repository: "test-app", Tag: "test"}
	machines := []*machineUpdateEntry{
		{
			leasableMachine: machine.NewLeasableMachine(client, ios, "", &fly.Machine{
				State:      machineState,
				ImageRef:   testImageRef,
				HostStatus: fly.HostStatusOk,
				Config: &fly.MachineConfig{
					Metadata: map[string]string{},
					Checks: map[string]fly.MachineCheck{
						"check1": {},
					},
				},
			}, false),
			launchInput: &fly.LaunchMachineInput{
				SkipLaunch: skipLaunch,
				Config: &fly.MachineConfig{
					Metadata: map[string]string{},
					Checks: map[string]fly.MachineCheck{
						"check1": {},
					},
				},
				MinSecretsVersion: nil,
			},
		},
	}

	strategy := &blueGreen{
		flaps:           client,
		maxConcurrent:   10,
		appConfig:       &appconfig.Config{},
		io:              ios,
		colorize:        ios.ColorScheme(),
		clearLinesAbove: func(int) {},
		timeout:         5 * time.Second,
		blueMachines:    machines,
		app:             &flaps.App{Name: "test-app"},
	}
	strategy.initialize()
	strategy.waitBeforeStop = 0
	strategy.waitBeforeCordon = 0
	strategy.uncordonRetryDelay = 0
	strategy.tagRetryDelay = 0
	strategy.launchRetryDelay = 0
	strategy.launchLookupDelay = 0
	strategy.imageRefRetryDelay = 0
	strategy.teardownRetryDelay = 0

	return strategy
}

// TestCreateGreenMachinesForceStartsRepresentative verifies that when the
// only blue machine in a process group with configured health checks would
// stay stopped (SkipLaunch=true), its green replacement is promoted to
// SkipLaunch=false so that at least one machine gets health-verified.
func TestCreateGreenMachinesForceStartsRepresentative(t *testing.T) {
	client := &mockFlapsClient{}
	ctx := context.Background()
	ctx = flapsutil.NewContextWithClient(ctx, client)

	// Simulate a stopped blue machine: SkipLaunch=true. It has configured
	// checks, so its green replacement must be force-started as the group's
	// health-check representative.
	strategy := newBlueGreenStrategyWithState(client, fly.MachineStateStopped, true)

	err := strategy.CreateGreenMachines(ctx)
	assert.NoError(t, err)
	assert.Len(t, strategy.greenMachines, 1, "expected one green machine to be created")

	client.mu.Lock()
	inputs := client.launchInputs
	client.mu.Unlock()

	assert.Len(t, inputs, 1, "expected one Launch call")
	assert.False(t, inputs[0].SkipLaunch,
		"green machine must be launched with SkipLaunch=false as the process group's health-check representative")
}

// makeMachineEntry constructs a machineUpdateEntry with just enough state to
// exercise forceStartRepresentatives: a process-group tag, a SkipLaunch value,
// and optional configured checks.
func makeMachineEntry(processGroup string, skipLaunch, hasChecks bool) *machineUpdateEntry {
	checks := map[string]fly.MachineCheck{}
	if hasChecks {
		checks["check1"] = fly.MachineCheck{}
	}

	return &machineUpdateEntry{
		launchInput: &fly.LaunchMachineInput{
			SkipLaunch: skipLaunch,
			Config: &fly.MachineConfig{
				Metadata: map[string]string{
					fly.MachineConfigMetadataKeyFlyProcessGroup: processGroup,
				},
				Checks: checks,
			},
		},
	}
}

// TestForceStartRepresentatives exercises the per-process-group selection
// logic that decides which green machines must be launched even when their
// blue counterparts were stopped.
func TestForceStartRepresentatives(t *testing.T) {
	t.Run("stopped group with checks forces the first machine", func(t *testing.T) {
		bg := &blueGreen{blueMachines: []*machineUpdateEntry{
			makeMachineEntry("app", true, true),
		}}

		assert.Equal(t, map[int]bool{0: true}, bg.forceStartRepresentatives())
	})

	t.Run("stopped group without checks is left alone", func(t *testing.T) {
		bg := &blueGreen{blueMachines: []*machineUpdateEntry{
			makeMachineEntry("worker", true, false),
		}}

		assert.Empty(t, bg.forceStartRepresentatives(),
			"no checks means no representative needed; green should mirror blue's stopped state")
	})

	t.Run("group with a natural starter needs no forcing", func(t *testing.T) {
		bg := &blueGreen{blueMachines: []*machineUpdateEntry{
			makeMachineEntry("app", true, true),  // stopped
			makeMachineEntry("app", false, true), // already going to start
		}}

		assert.Empty(t, bg.forceStartRepresentatives(),
			"a machine that already starts satisfies the invariant")
	})

	t.Run("multiple stopped in same group forces exactly one", func(t *testing.T) {
		bg := &blueGreen{blueMachines: []*machineUpdateEntry{
			makeMachineEntry("app", true, true),
			makeMachineEntry("app", true, true),
			makeMachineEntry("app", true, true),
		}}

		assert.Equal(t, map[int]bool{0: true}, bg.forceStartRepresentatives(),
			"only the first stopped machine in the group should be promoted")
	})

	t.Run("multiple stopped groups get one representative each", func(t *testing.T) {
		bg := &blueGreen{blueMachines: []*machineUpdateEntry{
			makeMachineEntry("app", true, true),
			makeMachineEntry("worker", true, true),
			makeMachineEntry("app", true, true),
			makeMachineEntry("worker", true, true),
		}}

		assert.Equal(t, map[int]bool{0: true, 1: true}, bg.forceStartRepresentatives(),
			"each process group with checks needs its own representative")
	})

	t.Run("only groups with checks get a representative", func(t *testing.T) {
		bg := &blueGreen{blueMachines: []*machineUpdateEntry{
			makeMachineEntry("app", true, true),     // has checks -> force
			makeMachineEntry("worker", true, false), // no checks -> mirror blue
		}}

		assert.Equal(t, map[int]bool{0: true}, bg.forceStartRepresentatives())
	})
}

// TestCreateGreenMachinesMirrorsBlueSkipLaunchForNonRepresentatives verifies
// that, given multiple stopped blue machines in a process group with checks,
// exactly one green is force-started and the rest inherit SkipLaunch=true
// (so they mirror the pre-deploy stopped state).
func TestCreateGreenMachinesMirrorsBlueSkipLaunchForNonRepresentatives(t *testing.T) {
	client := &mockFlapsClient{}
	ctx := context.Background()
	ctx = flapsutil.NewContextWithClient(ctx, client)

	ios := blueGreenTestStreams()
	blues := []*machineUpdateEntry{
		{
			leasableMachine: machine.NewLeasableMachine(client, ios, "", &fly.Machine{}, false),
			launchInput:     makeMachineEntry("app", true, true).launchInput,
		},
		{
			leasableMachine: machine.NewLeasableMachine(client, ios, "", &fly.Machine{}, false),
			launchInput:     makeMachineEntry("app", true, true).launchInput,
		},
		{
			leasableMachine: machine.NewLeasableMachine(client, ios, "", &fly.Machine{}, false),
			launchInput:     makeMachineEntry("app", true, true).launchInput,
		},
	}

	strategy := &blueGreen{
		flaps:           client,
		maxConcurrent:   10,
		appConfig:       &appconfig.Config{},
		io:              ios,
		colorize:        ios.ColorScheme(),
		clearLinesAbove: func(int) {},
		timeout:         5 * time.Second,
		blueMachines:    blues,
		app:             &flaps.App{Name: "test-app"},
	}
	strategy.initialize()
	strategy.waitBeforeStop = 0
	strategy.waitBeforeCordon = 0
	strategy.uncordonRetryDelay = 0

	err := strategy.CreateGreenMachines(ctx)
	assert.NoError(t, err)
	assert.Len(t, strategy.greenMachines, 3)

	client.mu.Lock()
	inputs := client.launchInputs
	client.mu.Unlock()

	require.Len(t, inputs, 3)
	started := 0
	for _, in := range inputs {
		if !in.SkipLaunch {
			started++
		}
	}
	assert.Equal(t, 1, started,
		"exactly one green machine in the group must be force-started; the rest mirror blue's stopped state")
}

// TestDeployWithStoppedBlueMachinesEnforcesHealthChecks verifies the full
// deploy pipeline when blue machines have SkipLaunch=true (auto-stopped).
//
// Before the fix, the deploy would silently succeed: green machines were
// never started and their health was faked as "1/1 passing".
//
// After the fix, the deploy must attempt real health checks and only succeed
// when they pass, or fail/roll back when they don't.
func TestDeployWithStoppedBlueMachinesEnforcesHealthChecks(t *testing.T) {
	t.Run("fails when health checks cannot be verified", func(t *testing.T) {
		// breakGet=true simulates the platform being unreachable for health polls.
		client := &mockFlapsClient{breakGet: true}
		ctx := context.Background()
		ctx = flapsutil.NewContextWithClient(ctx, client)

		strategy := newBlueGreenStrategyWithState(client, fly.MachineStateStopped, true)
		// Short timeout so the test doesn't hang.
		strategy.timeout = 500 * time.Millisecond

		err := strategy.Deploy(ctx)
		assert.Error(t, err,
			"deploy must fail when health checks cannot be verified, not silently succeed")
	})

	t.Run("succeeds when health checks pass", func(t *testing.T) {
		// Default mockFlapsClient.Get returns a passing machine.
		client := &mockFlapsClient{}
		ctx := context.Background()
		ctx = flapsutil.NewContextWithClient(ctx, client)

		strategy := newBlueGreenStrategyWithState(client, fly.MachineStateStopped, true)

		err := strategy.Deploy(ctx)
		assert.NoError(t, err, "deploy must succeed when health checks pass")
	})
}

// TestBlueGreenAbortsWhenGreenChecksFailAfterConfigChange exercises the
// primary value of the fix: catching an app-level misconfiguration that
// silently breaks health checks on the new deploy.
//
// Concrete real-world regressions this protects against:
//
//   - The new config changes `internal_port` (or the app now listens on a
//     different port), so the health probe can't reach the process at all.
//   - The app adds `force_ssl` (e.g. Phoenix's default) or another redirect
//     rule that traps the health probe with a 3xx, so `/` never returns 200.
//   - Any other startup-time regression that keeps the machine "running" but
//     makes the configured HTTP check fail.
//
// Pre-fix behaviour with auto-stopped blue machines: green machines were
// silently marked "1/1 passing" without ever running the check, blues were
// destroyed, and traffic hit a broken app. The representative-force-start
// fix ensures at least one green in each check-having group actually starts
// and gets polled — which is exactly what surfaces these regressions.
func TestBlueGreenAbortsWhenGreenChecksFailAfterConfigChange(t *testing.T) {
	// unhealthyGet=true makes the mock return a Machine whose one configured
	// check reports Critical, mimicking any of the misconfiguration modes
	// listed above from the poller's point of view.
	client := &mockFlapsClient{unhealthyGet: true}
	ctx := context.Background()
	ctx = flapsutil.NewContextWithClient(ctx, client)

	// Every blue is stopped (auto_stop_machines scenario). Without the fix,
	// all greens would inherit SkipLaunch=true and skip health polling
	// entirely — the misconfiguration would slip through undetected.
	strategy := newBlueGreenStrategyWithState(client, fly.MachineStateStopped, true)
	strategy.timeout = 500 * time.Millisecond // don't let the test hang

	err := strategy.Deploy(ctx)
	assert.Error(t, err,
		"deploy must abort when the representative green machine's health checks fail, "+
			"even though blue machines were all auto-stopped "+
			"(config regressions like a bad internal_port or force_ssl redirect must be caught)")
}

// ---------------------------------------------------------------------------
// Tests for DetectMultipleImageVersions / image-ref lookup robustness
// ---------------------------------------------------------------------------

// newStrategyWithImages builds a blueGreen whose blue machines each carry a
// specific ImageRef so DetectMultipleImageVersions can be exercised without
// reaching the rest of the deploy pipeline.
func newStrategyWithImages(client flapsutil.FlapsClient, images ...fly.MachineImageRef) *blueGreen {
	ios := blueGreenTestStreams()
	var machines []*machineUpdateEntry
	for _, img := range images {
		machines = append(machines, &machineUpdateEntry{
			leasableMachine: machine.NewLeasableMachine(client, ios, "", &fly.Machine{
				ID: func() string {
					if img.Tag != "" {
						return "m-" + img.Tag
					}

					return fmt.Sprintf("m-unreachable-%d", len(machines))
				}(),
				ImageRef:   img,
				HostStatus: fly.HostStatusOk,
				Config:     &fly.MachineConfig{Metadata: map[string]string{}},
			}, false),
			launchInput: &fly.LaunchMachineInput{
				Config: &fly.MachineConfig{Metadata: map[string]string{}},
			},
		})
	}
	strategy := &blueGreen{
		flaps:         client,
		maxConcurrent: 10,
		appConfig:     &appconfig.Config{AppName: "test-app"},
		io:            ios,
		colorize:      ios.ColorScheme(),
		timeout:       5 * time.Second,
		blueMachines:  machines,
		app:           &flaps.App{Name: "test-app"},
	}
	strategy.initialize()
	strategy.imageRefRetryDelay = 0

	return strategy
}

// TestDetectMultipleImageVersions_SingleImage verifies the happy path:
// all machines on the same image passes the check.
func TestDetectMultipleImageVersions_SingleImage(t *testing.T) {
	client := &mockFlapsClient{}
	ctx := context.Background()

	sameImage := fly.MachineImageRef{Repository: "registry.fly.io/myapp", Tag: "deployment-01"}
	strategy := newStrategyWithImages(client, sameImage, sameImage, sameImage)

	err := strategy.DetectMultipleImageVersions(ctx)
	assert.NoError(t, err)
}

// TestDetectMultipleImageVersions_DifferentImages verifies that genuinely
// different image versions across blue machines are still caught.
func TestDetectMultipleImageVersions_DifferentImages(t *testing.T) {
	client := &mockFlapsClient{}
	ctx := context.Background()

	imgA := fly.MachineImageRef{Repository: "registry.fly.io/myapp", Tag: "deployment-01"}
	imgB := fly.MachineImageRef{Repository: "registry.fly.io/myapp", Tag: "deployment-02"}
	strategy := newStrategyWithImages(client, imgA, imgA, imgB)

	err := strategy.DetectMultipleImageVersions(ctx)
	assert.ErrorIs(t, err, ErrMultipleImageVersions)
	assert.True(t, flyerr.IsExpected(err))
}

// TestDetectMultipleImageVersions_EmptyImageRefRefreshSucceeds verifies that
// when one machine's ImageRef comes back empty from the list API, a fresh Get
// returning real image data allows the check to proceed.
func TestDetectMultipleImageVersions_EmptyImageRefRefreshSucceeds(t *testing.T) {
	realImage := fly.MachineImageRef{Repository: "registry.fly.io/myapp", Tag: "deployment-01"}

	// The mock Get returns a machine on a healthy host with a real ImageRef.
	client := &mockFlapsClient{
		GetFunc: func(_ context.Context, _ string, machineID string) (*fly.Machine, error) {
			return &fly.Machine{ID: machineID, ImageRef: realImage, HostStatus: fly.HostStatusOk}, nil
		},
	}
	ctx := context.Background()

	// One machine has the correct image; one has an empty ImageRef (simulates
	// the list API returning incomplete data for an unreachable host).
	strategy := newStrategyWithImages(client,
		realImage,
		fly.MachineImageRef{}, // empty — should be refreshed via Get
	)

	err := strategy.DetectMultipleImageVersions(ctx)
	assert.NoError(t, err, "deploy should succeed when the refreshed machine carries the same image")
}

// TestDetectMultipleImageVersions_UnreachableHostStatus_Proceeds verifies the
// primary detection path: the list API itself reports host_status=unreachable.
// The machine must be excluded from the image tally without any Get lookups,
// and the deploy proceeds (the machine gets replaced on a healthy host).
func TestDetectMultipleImageVersions_UnreachableHostStatus_Proceeds(t *testing.T) {
	realImage := fly.MachineImageRef{Repository: "registry.fly.io/test-app", Tag: "deployment-01"}

	// breakGet guards the "no Get lookups" claim: if the code wrongly fell
	// back to a Get here, the refresh loop would burn retries; the outcome
	// stays the same but the explicit HostStatus must short-circuit first.
	client := &mockFlapsClient{breakGet: true}
	ctx := context.Background()

	strategy := newStrategyWithImages(client, realImage, realImage, fly.MachineImageRef{})
	strategy.blueMachines[2].leasableMachine.Machine().HostStatus = fly.HostStatusUnreachable

	err := strategy.DetectMultipleImageVersions(ctx)
	assert.NoError(t, err,
		"a machine on an unreachable host must not block the deploy — it gets replaced")
}

// TestDetectMultipleImageVersions_UnknownHostStatus_Proceeds verifies that any
// host status other than "ok" — not just "unreachable" — excludes the machine
// from image verification: an unknown host can't be trusted to respond either.
func TestDetectMultipleImageVersions_UnknownHostStatus_Proceeds(t *testing.T) {
	realImage := fly.MachineImageRef{Repository: "registry.fly.io/test-app", Tag: "deployment-01"}

	client := &mockFlapsClient{breakGet: true}
	ctx := context.Background()

	strategy := newStrategyWithImages(client, realImage, realImage, fly.MachineImageRef{})
	strategy.blueMachines[2].leasableMachine.Machine().HostStatus = fly.HostStatusUnknown

	err := strategy.DetectMultipleImageVersions(ctx)
	assert.NoError(t, err,
		"a machine on an unknown host must not block the deploy — it gets replaced")
}

// TestDetectMultipleImageVersions_UnreachableHost_Proceeds verifies the
// reported production scenario: 36 ok machines + 1 whose refreshed data comes
// back with host_status=unreachable. The deploy must proceed (replacing the
// unreachable machine), not fail with a misleading "different images" error.
func TestDetectMultipleImageVersions_UnreachableHost_Proceeds(t *testing.T) {
	realImage := fly.MachineImageRef{Repository: "registry.fly.io/test-app", Tag: "deployment-01"}

	client := &mockFlapsClient{
		GetFunc: func(_ context.Context, _ string, machineID string) (*fly.Machine, error) {
			return &fly.Machine{
				ID:         machineID,
				HostStatus: fly.HostStatusUnreachable,
				ImageRef:   fly.MachineImageRef{},
			}, nil
		},
	}
	ctx := context.Background()

	images := make([]fly.MachineImageRef, 36)
	for i := range images {
		images[i] = realImage
	}
	images = append(images, fly.MachineImageRef{}) // 1 unreachable
	strategy := newStrategyWithImages(client, images...)

	err := strategy.DetectMultipleImageVersions(ctx)
	assert.NoError(t, err,
		"unreachable machines must not block the deploy — they get replaced")
}

// TestDetectMultipleImageVersions_RealConflictStillBlocks ensures that
// skipping unreachable machines does not bypass a genuine image-version
// conflict among the reachable machines.
func TestDetectMultipleImageVersions_RealConflictStillBlocks(t *testing.T) {
	imgA := fly.MachineImageRef{Repository: "registry.fly.io/test-app", Tag: "deployment-01"}
	imgB := fly.MachineImageRef{Repository: "registry.fly.io/test-app", Tag: "deployment-02"}

	// Get returns the unreachable machine with empty ImageRef.
	client := &mockFlapsClient{
		GetFunc: func(_ context.Context, _ string, machineID string) (*fly.Machine, error) {
			return &fly.Machine{ID: machineID, HostStatus: fly.HostStatusUnreachable}, nil
		},
	}
	ctx := context.Background()

	// Two machines with different real images + 1 unreachable.
	strategy := newStrategyWithImages(client, imgA, imgB, fly.MachineImageRef{})

	err := strategy.DetectMultipleImageVersions(ctx)
	assert.ErrorIs(t, err, ErrMultipleImageVersions,
		"unreachable machines must not mask a genuine image-version conflict")
}

// TestDetectMultipleImageVersions_GetError_Proceeds verifies that a hard Get
// failure (API error) after all retries is treated like an unreachable host:
// the machine is skipped and replaced, not reported as a version conflict.
func TestDetectMultipleImageVersions_GetError_Proceeds(t *testing.T) {
	realImage := fly.MachineImageRef{Repository: "registry.fly.io/test-app", Tag: "deployment-01"}
	client := &mockFlapsClient{breakGet: true}
	ctx := context.Background()

	strategy := newStrategyWithImages(client,
		realImage,
		fly.MachineImageRef{},
	)
	strategy.imageRefRetryAttempts = 1

	err := strategy.DetectMultipleImageVersions(ctx)
	assert.NoError(t, err,
		"a machine whose image cannot be verified must be replaced, not block the deploy")
}

// TestFormatDestroyCommand verifies the destroy-command formatter produces
// copy-paste-ready output for both single and multi-machine cases.
func TestFormatDestroyCommand(t *testing.T) {
	t.Run("single machine", func(t *testing.T) {
		cmd := formatDestroyCommand("my-app", []string{"abc123"})
		assert.Equal(t, "fly machine destroy --force -a my-app abc123", cmd)
	})

	t.Run("multiple machines uses backslash continuation", func(t *testing.T) {
		cmd := formatDestroyCommand("my-app", []string{"aaa111", "bbb222", "ccc333"})
		assert.Contains(t, cmd, "fly machine destroy --force -a my-app")
		assert.Contains(t, cmd, "aaa111")
		assert.Contains(t, cmd, "bbb222")
		assert.Contains(t, cmd, "ccc333")
		// Must have backslash continuations so each ID is on its own line.
		assert.Contains(t, cmd, " \\\n", "expected backslash continuation for multi-machine command")
	})
}

// TestTagBlueMachinesAsSafeForDeletion covers the checkpointing step's
// resilience guarantees. The tag is best-effort metadata used by operators
// to identify hanging blue machines; a transient flaps failure here must
// never abort the deployment (or we'd leave blue and green versions serving
// traffic side-by-side).
func TestTagBlueMachinesAsSafeForDeletion(t *testing.T) {
	ctx := context.Background()

	t.Run("succeeds immediately when no errors occur", func(t *testing.T) {
		client := &mockFlapsClient{}
		bg := newBlueGreenStrategy(client, 3)

		err := bg.TagBlueMachinesAsSafeForDeletion(ctx)
		assert.NoError(t, err)
	})

	t.Run("succeeds after transient 408s are retried", func(t *testing.T) {
		client := &mockFlapsClient{setMetadataTransientFailures: 2}
		bg := newBlueGreenStrategy(client, 1)

		err := bg.TagBlueMachinesAsSafeForDeletion(ctx)
		assert.NoError(t, err)

		client.mu.Lock()
		remaining := client.setMetadataTransientFailures
		client.mu.Unlock()
		assert.Equal(t, 0, remaining, "all transient failures should be consumed by retries")
	})

	t.Run("returns nil when retries are exhausted (non-fatal)", func(t *testing.T) {
		// setMetadataTransientFailures greater than the attempt budget forces
		// the retry loop to give up. The deployment must still proceed.
		client := &mockFlapsClient{setMetadataTransientFailures: 100}
		bg := newBlueGreenStrategy(client, 2)
		bg.tagRetryAttempts = 3

		err := bg.TagBlueMachinesAsSafeForDeletion(ctx)
		assert.NoError(t, err, "tag failures must be non-fatal so both blue+green don't stay live")
	})

	t.Run("does not retry non-transient errors", func(t *testing.T) {
		client := &mockFlapsClient{breakSetMetadata: true}
		bg := newBlueGreenStrategy(client, 1)
		bg.tagRetryAttempts = 5

		start := time.Now()
		err := bg.TagBlueMachinesAsSafeForDeletion(ctx)
		elapsed := time.Since(start)

		assert.NoError(t, err)
		// Non-transient errors bail out on the first attempt, so this must
		// finish quickly — no exponential back-off between 5 retries.
		assert.Less(t, elapsed, 500*time.Millisecond, "non-transient failures should not incur retry delay")
	})
}

// TestDeployContinuesWhenCheckpointFails guards against a regression where a
// transient failure of the safe-to-destroy tagging step (SetMetadata against
// blue machines) aborts the deployment after green machines have already
// been made ready for traffic. In that state the previous behaviour left
// both blue and green machines serving traffic side-by-side; the deployment
// must instead complete end-to-end even when SetMetadata never succeeds.
func TestDeployContinuesWhenCheckpointFails(t *testing.T) {
	client := &mockFlapsClient{setMetadataTransientFailures: 999}
	ctx := flapsutil.NewContextWithClient(context.Background(), client)
	strategy := newBlueGreenStrategy(client, 2)
	strategy.tagRetryAttempts = 2

	err := strategy.Deploy(ctx)
	assert.NoError(t, err, "a persistent SetMetadata failure must not abort the deploy")

	// All blue machines must have been destroyed; leaving any of them alive
	// alongside green would be the exact bug this test protects against.
	client.mu.Lock()
	destroyed := len(client.destroyCalls)
	client.mu.Unlock()
	assert.Equal(t, 2, destroyed, "both blue machines should be destroyed at the end of the deploy")
}

// TestCreateGreenMachinesRetriesLaunchTransients verifies the client-side
// pseudo-idempotency logic wrapped around flaps.Launch:
//
//   - a pre-request transport failure (guaranteed the request never reached
//     flaps) is retried and eventually succeeds without creating extras;
//   - an ambiguous 408 that was actually a silent success on the flaps side
//     is deduplicated via the launch-id metadata lookup so we never end up
//     with a duplicate green machine;
//   - a failed or stale lookup after a 408 cannot trigger a second launch;
//   - a non-transient error (e.g. a 4xx validation error) still fails fast.
func TestCreateGreenMachinesRetriesLaunchTransients(t *testing.T) {
	ctx := context.Background()

	t.Run("dial timeout exhausts the bounded launch budget", func(t *testing.T) {
		calls := 0
		client := &mockFlapsClient{LaunchFunc: func(context.Context, string, fly.LaunchMachineInput) (*fly.Machine, error) {
			calls++

			return nil, fmt.Errorf("launch: %w", &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded})
		}}
		bg := newBlueGreenStrategy(client, 1)
		bg.launchRetryAttempts = 3
		bg.launchRetryDelay = 0
		_, err := bg.launchGreenMachineWithRetry(ctx, &fly.LaunchMachineInput{}, "launch-id")
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
		require.Equal(t, 3, calls)
	})

	t.Run("succeeds after transient pre-request failures", func(t *testing.T) {
		client := &mockFlapsClient{launchPreRequestTransientFailures: 2}
		ctx := flapsutil.NewContextWithClient(ctx, client)
		bg := newBlueGreenStrategy(client, 1)
		bg.launchRetryAttempts = 3

		err := bg.CreateGreenMachines(ctx)
		assert.NoError(t, err)

		client.mu.Lock()
		remaining := client.launchPreRequestTransientFailures
		launched := len(client.launchInputs)
		client.mu.Unlock()
		assert.Equal(t, 0, remaining, "transient failures should be consumed by retries")
		assert.Equal(t, 1, launched, "a truly-failed launch should only produce one committed machine")
	})

	t.Run("deduplicates silent-success 408 via launch-id lookup", func(t *testing.T) {
		// The mock commits the machine internally but returns 408. The retry
		// loop must see the committed machine via List and reuse it instead
		// of launching again.
		client := &mockFlapsClient{launchSilentSuccessFailures: 1}
		ctx := flapsutil.NewContextWithClient(ctx, client)
		bg := newBlueGreenStrategy(client, 1)
		bg.launchRetryAttempts = 3

		err := bg.CreateGreenMachines(ctx)
		assert.NoError(t, err)

		client.mu.Lock()
		committedMachines := len(client.machines)
		launchCalls := len(client.launchInputs)
		client.mu.Unlock()

		assert.Equal(t, 1, committedMachines, "exactly one green machine must exist — the silent-success one")
		assert.Equal(t, 1, launchCalls, "idempotency lookup must skip the second Launch call")
		assert.Len(t, bg.greenMachines, 1, "the tracked green machine set must not contain duplicates")
	})

	t.Run("a timeout with no visible commit stops safely", func(t *testing.T) {
		client := &mockFlapsClient{launchTransient408Failures: 1}
		bg := newBlueGreenStrategy(client, 1)
		err := bg.CreateGreenMachines(flapsutil.NewContextWithClient(ctx, client))
		assert.ErrorContains(t, err, "could not confirm green Machine")
		assert.Empty(t, client.machines)
	})

	t.Run("unconfirmed timeout never replays the create", func(t *testing.T) {
		for _, lookupFails := range []bool{true, false} {
			client := &mockFlapsClient{launchSilentSuccessFailures: 1, breakList: lookupFails, omitListedMachines: !lookupFails}
			bg := newBlueGreenStrategy(client, 1)
			err := bg.CreateGreenMachines(flapsutil.NewContextWithClient(ctx, client))
			assert.ErrorContains(t, err, "could not confirm green Machine")
			assert.Len(t, client.launchInputs, 1)
			assert.Len(t, client.machines, 1)
		}
	})

	t.Run("does not retry non-transient errors", func(t *testing.T) {
		client := &mockFlapsClient{breakLaunch: true}
		ctx := flapsutil.NewContextWithClient(ctx, client)
		bg := newBlueGreenStrategy(client, 1)
		bg.launchRetryAttempts = 5

		start := time.Now()
		err := bg.CreateGreenMachines(ctx)
		elapsed := time.Since(start)

		assert.Error(t, err)
		assert.Less(t, elapsed, 500*time.Millisecond, "non-retryable errors must fail fast")
	})
}

// TestBlueTeardownRetriesTransientFailures covers the Cordon/Stop/Destroy
// retries added to the bluegreen teardown stages. All three are idempotent,
// so transient flaps failures (typically 408 propagated from flyd) must not
// leave blue machines cordoned-but-not-stopped or hanging around after
// destroy — the observable pain point behind the resilience work.
func TestBlueTeardownRetriesTransientFailures(t *testing.T) {
	ctx := context.Background()

	t.Run("Cordon retries transient failures", func(t *testing.T) {
		client := &mockFlapsClient{cordonTransientFailures: 2}
		bg := newBlueGreenStrategy(client, 1)
		bg.teardownRetryAttempts = 5

		err := bg.CordonBlueMachines(ctx)
		assert.NoError(t, err)

		client.mu.Lock()
		remaining := client.cordonTransientFailures
		client.mu.Unlock()
		assert.Equal(t, 0, remaining, "all transient failures should be consumed by retries")
	})

	t.Run("Stop retries transient failures", func(t *testing.T) {
		client := &mockFlapsClient{stopTransientFailures: 2}
		bg := newBlueGreenStrategy(client, 1)
		bg.teardownRetryAttempts = 5

		err := bg.StopBlueMachines(ctx)
		assert.NoError(t, err)

		client.mu.Lock()
		remaining := client.stopTransientFailures
		client.mu.Unlock()
		assert.Equal(t, 0, remaining, "all transient failures should be consumed by retries")
	})

	t.Run("Destroy retries transient failures", func(t *testing.T) {
		client := &mockFlapsClient{destroyTransientFailures: 2}
		bg := newBlueGreenStrategy(client, 1)
		bg.teardownRetryAttempts = 5

		err := bg.DestroyBlueMachines(ctx)
		assert.NoError(t, err)

		client.mu.Lock()
		remaining := client.destroyTransientFailures
		client.mu.Unlock()
		assert.Equal(t, 0, remaining, "all transient failures should be consumed by retries")
		assert.Empty(t, bg.hangingBlueMachines,
			"blue machines that were successfully destroyed on retry must NOT be reported as hanging")
	})

	t.Run("Destroy reports machines left when retries exhaust", func(t *testing.T) {
		// Force way more failures than the retry budget for one Machine. The
		// others must still be destroyed, and the leftover must fail the
		// deploy rather than exit 0 (superfly/flyctl#6276).
		client := &mockFlapsClient{}
		client.destroyFunc = func(id string) error {
			if id == "1" {
				return &flaps.FlapsError{ResponseStatusCode: http.StatusRequestTimeout, OriginalError: errors.New("timeout")}
			}

			return nil
		}
		bg := newBlueGreenStrategy(client, 3)
		for _, entry := range bg.blueMachines {
			entry.launchInput.ID = entry.leasableMachine.Machine().ID
		}
		bg.teardownRetryAttempts = 3

		err := bg.DestroyBlueMachines(ctx)
		assert.ErrorContains(t, err, "1 blue machine(s) were not destroyed: 1")
		assert.Equal(t, []string{"1"}, bg.hangingBlueMachines,
			"a machine that couldn't be destroyed must be reported to the user for manual cleanup")
		destroyed := map[string]bool{}
		for _, c := range client.destroyCalls {
			destroyed[c.input.ID] = true
		}
		assert.True(t, destroyed["2"] && destroyed["3"], "one failed destroy must not stop the others")
	})

	t.Run("Cordon warns but continues when retries exhaust", func(t *testing.T) {
		client := &mockFlapsClient{cordonTransientFailures: 100}
		bg := newBlueGreenStrategy(client, 1)
		bg.teardownRetryAttempts = 2

		err := bg.CordonBlueMachines(ctx)
		assert.NoError(t, err, "cordon exhaustion must not fail the deploy")
	})

	t.Run("Stop warns but continues when retries exhaust", func(t *testing.T) {
		client := &mockFlapsClient{stopTransientFailures: 100}
		bg := newBlueGreenStrategy(client, 1)
		bg.teardownRetryAttempts = 2

		err := bg.StopBlueMachines(ctx)
		assert.NoError(t, err, "stop exhaustion must not fail the deploy — destroy will force-kill")
	})
}

// TestCreateGreenMachinesStampsLaunchID verifies that every green machine
// launched during a bluegreen deployment carries a unique idempotency tag
// in its config metadata. Without this tag the retry loop couldn't detect
// silent-success 408s from flaps.
func TestCreateGreenMachinesStampsLaunchID(t *testing.T) {
	client := &mockFlapsClient{}
	ctx := flapsutil.NewContextWithClient(context.Background(), client)
	bg := newBlueGreenStrategy(client, 3)

	err := bg.CreateGreenMachines(ctx)
	require.NoError(t, err)

	client.mu.Lock()
	inputs := append([]fly.LaunchMachineInput(nil), client.launchInputs...)
	client.mu.Unlock()

	require.Len(t, inputs, 3, "one launch per blue machine")

	seen := map[string]struct{}{}
	for _, in := range inputs {
		require.NotNil(t, in.Config)
		id := in.Config.Metadata[flyctlBGLaunchIDMetadataKey]
		assert.NotEmpty(t, id, "every launched green machine must carry a launch-id idempotency tag")
		_, dup := seen[id]
		assert.False(t, dup, "launch-id must be unique per intended green machine, got a duplicate: %s", id)
		seen[id] = struct{}{}
	}
}

func TestBlueGreenQuotaRejection(t *testing.T) {
	for _, created := range []int{0, 2} {
		t.Run(fmt.Sprintf("after_%d_creates", created), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			rejected := make(chan struct{})
			var calls atomic.Int32
			refusal := &flaps.FlapsError{
				OriginalError:      fmt.Errorf("Your organization has reached its machine limit. Please contact billing@fly.io"),
				ResponseStatusCode: http.StatusUnprocessableEntity,
			}
			client := &mockFlapsClient{leases: make(map[string]struct{})}
			client.LaunchFunc = func(ctx context.Context, _ string, input fly.LaunchMachineInput) (*fly.Machine, error) {
				n := int(calls.Add(1))
				if n > created {
					if n == created+1 {
						close(rejected)
					}

					return nil, refusal
				}
				// Keep a successful create in flight until a concurrent create is rejected.
				if n == 2 {
					select {
					case <-rejected:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				id := fmt.Sprintf("green-%d", n)
				client.mu.Lock()
				client.leases[id] = struct{}{}
				client.mu.Unlock()

				return &fly.Machine{ID: id, LeaseNonce: "launch-lease", Config: input.Config}, nil
			}
			strategy := newBlueGreenStrategy(client, 6)
			err := strategy.Deploy(ctx)
			require.ErrorIs(t, err, ErrCreateGreenMachine)
			require.ErrorIs(t, err, refusal)
			require.ErrorContains(t, err, "Your organization has reached its machine limit")
			require.EqualValues(t, 6, calls.Load(), "quota refusals must not be retried")
			require.Len(t, strategy.greenMachines, created, "include successful in-flight creates")
			require.Empty(t, client.leases, "release successful launch leases before rollback")
			require.NoError(t, strategy.Rollback(ctx, err))
			var destroyed []string
			for _, call := range client.destroyCalls {
				destroyed = append(destroyed, call.input.ID)
				assert.True(t, call.input.Kill)
				assert.Empty(t, call.nonce, "launch leases have already been released")
			}
			var want []string
			for n := 1; n <= created; n++ {
				want = append(want, fmt.Sprintf("green-%d", n))
			}
			assert.ElementsMatch(t, want, destroyed, "destroy exactly the created greens, never a blue")
		})
	}
}

func TestBlueGreenRollbackAfterPlacementFailure(t *testing.T) {
	placementErr := errors.New("machine placement is still in progress")
	notFound := &flaps.FlapsError{ResponseStatusCode: http.StatusNotFound, OriginalError: errors.New("404 not found")}
	client := &mockFlapsClient{}
	launches := 0
	greens := map[string]*fly.Machine{}
	client.GetFunc = func(_ context.Context, _, id string) (*fly.Machine, error) {
		return greens[id], nil
	}
	client.LaunchFunc = func(_ context.Context, _ string, in fly.LaunchMachineInput) (*fly.Machine, error) {
		launches++
		if launches == 5 {
			// Another deploy in the same second can share the timestamp tag.
			client.machines = []*fly.Machine{{ID: "other-deploy-green", Config: &fly.MachineConfig{
				Metadata: map[string]string{
					fly.MachineConfigMetadataKeyFlyctlBGTag: in.Config.Metadata[fly.MachineConfigMetadataKeyFlyctlBGTag],
					flyctlBGLaunchIDMetadataKey:             "other-launch",
				},
			}}}

			return nil, placementErr
		}

		id := fmt.Sprintf("green-%d", launches)
		greens[id] = &fly.Machine{ID: id, Version: "v1", Cordoned: true, Config: in.Config}

		return greens[id], nil
	}
	client.destroyFunc = func(id string) error {
		switch id {
		case "green-2":
			return notFound
		case "green-3":
			return errors.New("lease conflict")
		}

		return nil
	}
	fixture := newBlueGreenStrategy(client, 5)
	defer fixture.ctrlcHook.Done()
	var stderr blueGreenOutputBuffer
	fixture.io.ErrOut = &stderr
	md := &machineDeployment{
		app: fixture.app, io: fixture.io, colorize: fixture.colorize,
		flapsClient: client, maxConcurrent: 1,
	}
	err := md.updateUsingBlueGreenStrategy(t.Context(), fixture.blueMachines)
	assert.ErrorIs(t, err, placementErr)
	assert.ErrorIs(t, err, ErrCreateGreenMachine)
	var attempted []string
	for _, call := range client.destroyCalls {
		attempted = append(attempted, call.input.ID)
	}
	assert.Equal(t, []string{"green-1", "green-2", "green-3", "green-4"}, attempted)
	assert.Contains(t, stderr.String(), "green-2: 404 not found")
	assert.Contains(t, stderr.String(), "green-3: lease conflict")
	assert.NotContains(t, stderr.String(), "Deleted machine green-2")
	assert.NotContains(t, stderr.String(), "Deleted machine green-3")
	assert.Contains(t, stderr.String(), "Deleted machine green-4")
}

func TestBlueGreenRollbackCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := &mockFlapsClient{}
	bg := newBlueGreenStrategy(client, 3)
	defer bg.ctrlcHook.Done()
	bg.greenMachines, bg.blueMachines = bg.blueMachines, nil
	client.destroyFunc = func(string) error {
		cancel()
		return ctx.Err()
	}
	err := bg.Rollback(ctx, ErrCreateGreenMachine)
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, client.destroyCalls, 1)
	assert.ErrorContains(t, err, "could not destroy green machine 1: context canceled")
	assert.ErrorContains(t, err, "skipped green machine 2: context canceled")
	assert.ErrorContains(t, err, "skipped green machine 3: context canceled")
}

func TestBlueGreenRollbackAfterTrafficSwitch(t *testing.T) {
	client := &mockFlapsClient{}
	bg := newBlueGreenStrategy(client, 1)
	defer bg.ctrlcHook.Done()
	bg.greenMachines, bg.blueMachines = bg.blueMachines, nil
	bg.rollbackLog.canDeleteGreenMachines = false
	for _, cause := range []error{ErrAborted, ErrCordonBlueMachines, ErrDestroyBlueMachines} {
		require.NoError(t, bg.Rollback(t.Context(), cause))
	}
	assert.Empty(t, client.destroyCalls)
}

func TestGreenLaunchRollbackAfterTimeout(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		lookups int
	}{
		{"third lookup denied", time.Minute, 3},
		{"deadline before first lookup", 100 * time.Millisecond, 0},
		{"lookup deadline", 2 * time.Second, 2},
		{"no extra wait", 0, 3},
		{"uncordoned clone without extra wait", 0, 1},
		{"never visible", time.Minute, 8},
		{"local deadline", time.Minute, 8},
		{"abort create", time.Minute, 0},
		{"stalled lookup after 503", time.Minute, 1},
		{"empty lookup after 503", time.Minute, 3},
		{"incomplete after 503", time.Minute, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				launches, lookups := 0, 0
				abort := make(chan struct{})
				var destroyed []string
				greens := map[string]*fly.Machine{}
				var clone *fly.Machine
				client := &mock.FlapsClient{
					LaunchFunc: func(ctx context.Context, _ string, input fly.LaunchMachineInput) (*fly.Machine, error) {
						launches++
						if launches >= 3 {
							switch tc.name {
							case "incomplete after 503":
								clone = &fly.Machine{ID: "other", IncompleteConfig: input.Config}
								fallthrough
							case "stalled lookup after 503", "empty lookup after 503":
								return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusServiceUnavailable, OriginalError: errors.New("unavailable")}
							}
							if tc.name == "abort create" {
								close(abort)
							}
							if tc.name == "local deadline" || tc.name == "abort create" {
								<-ctx.Done()
								return nil, ctx.Err()
							}
							if tc.name == "uncordoned clone without extra wait" {
								clone = &fly.Machine{ID: "clone", Version: "other", Config: input.Config}
							}

							return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusRequestTimeout, OriginalError: errors.New("timeout")}
						}
						id := fmt.Sprintf("green-%d", launches)
						m := &fly.Machine{ID: id, Version: "initial", Cordoned: true, Config: input.Config}
						greens[id] = m

						return m, nil
					},
					ListFunc: func(ctx context.Context, _, _ string) ([]*fly.Machine, error) {
						lookups++
						if tc.name == "stalled lookup after 503" {
							<-ctx.Done()
							return nil, ctx.Err()
						}
						if clone != nil {
							return []*fly.Machine{clone}, nil
						}
						if tc.name == "third lookup denied" && lookups == 3 {
							return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusForbidden, OriginalError: errors.New("denied")}
						}

						return nil, nil
					},
					GetFunc: func(_ context.Context, _, id string) (*fly.Machine, error) {
						current := *greens[id]
						if id == "green-1" {
							current.Version = "updated"
						}

						return &current, nil
					},
					DestroyFunc: func(_ context.Context, _ string, input fly.RemoveMachineInput, _ string) error {
						destroyed = append(destroyed, input.ID)

						return nil
					},
				}
				ios, _, _, _ := iostreams.Test()
				bg := &blueGreen{app: &flaps.App{Name: "app"}, flaps: client, io: ios, colorize: ios.ColorScheme(),
					timeout: tc.timeout, aborted: abort, maxConcurrent: 1, launchRetryAttempts: 3,
					launchLookupDelay: 500 * time.Millisecond, launchRetryDelay: 500 * time.Millisecond}
				for range 3 {
					input := &fly.LaunchMachineInput{Config: &fly.MachineConfig{Metadata: map[string]string{}}}
					bg.blueMachines = append(bg.blueMachines, &machineUpdateEntry{launchInput: input})
				}
				err := bg.CreateGreenMachines(t.Context())
				require.Error(t, err)
				require.Equal(t, 3, launches)
				require.Equal(t, tc.lookups, lookups)
				err = bg.Rollback(t.Context(), errors.Join(err, ErrCreateGreenMachine))
				require.Equal(t, []string{"green-2"}, destroyed)
				require.ErrorContains(t, err, "green machine green-1 changed")
				if tc.name == "incomplete after 503" {
					require.Equal(t, 1, lookups, "never adopt an unsafe match on a later poll")
					require.ErrorContains(t, err, "incomplete green Machine")
				}
			})
		})
	}
}

// The extra lookup window can outlast the blue leases. Verify the entire
// blue set before any green takes traffic, even if its own blue is current.
func TestLateGreenLaunchRequiresOriginalBlueLeases(t *testing.T) {
	for _, tc := range []string{"held", "other owner", "new version", "expired during checks", "missing", "denied", "early lookup", "local deadline with lost lease", "green updated", "green uncordoned", "tag removed", "green deleted"} {
		t.Run(tc, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ios, _, _, _ := iostreams.Test()
				var ready, reads atomic.Int32
				lists := 0
				cfg := &fly.MachineConfig{Metadata: map[string]string{flyctlBGLaunchIDMetadataKey: "launch"}}
				green := fly.Machine{ID: "green", Version: "new", Cordoned: true, Config: cfg}
				var destroyed []string
				client := &mock.FlapsClient{
					LaunchFunc: func(ctx context.Context, _ string, _ fly.LaunchMachineInput) (*fly.Machine, error) {
						if tc == "local deadline with lost lease" {
							<-ctx.Done()
							return nil, ctx.Err()
						}
						return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusRequestTimeout, OriginalError: errors.New("timeout")}
					},
					ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
						lists++
						if lists < 4 && tc != "early lookup" && tc != "local deadline with lost lease" {
							return nil, nil
						}

						return []*fly.Machine{&green}, nil
					},
					GetFunc: func(_ context.Context, app, id string) (*fly.Machine, error) {
						current := green
						if app != "app" || id != green.ID {
							return nil, errors.New("wrong green target")
						}
						switch tc {
						case "green updated":
							current.Version = "newer"
						case "green uncordoned":
							current.Cordoned = false
						case "tag removed":
							current.Config = &fly.MachineConfig{}
						case "green deleted":
							return nil, flaps.ErrFlapsNotFound
						}

						return &current, nil
					},
					DestroyFunc: func(_ context.Context, _ string, input fly.RemoveMachineInput, _ string) error {
						destroyed = append(destroyed, input.ID)

						return nil
					},
					FindLeaseFunc: func(ctx context.Context, app, id string) (*fly.MachineLease, error) {
						reads.Add(1)
						data := &fly.MachineLeaseData{Nonce: id + "-nonce", Version: "old", ExpiresAt: time.Now().Add(time.Minute).Unix()}
						if tc == "expired during checks" {
							if id == "first" {
								data.ExpiresAt = time.Now().Add(time.Second).Unix()
							} else {
								time.Sleep(2 * time.Second)
							}
						}
						if app != "app" || (id != "first" && id != "second") {
							return nil, errors.New("wrong lease target")
						}
						if tc == "other owner" && id == "first" {
							// Canceling a sibling read must not classify the deploy as interrupted.
							<-ctx.Done()

							return nil, ctx.Err()
						}
						if id == "second" {
							switch tc {
							case "other owner":
								data.Nonce = "other"
							case "new version":
								data.Version = "changed"
							case "missing", "local deadline with lost lease":
								return nil, nil
							case "denied":
								return nil, errors.New("forbidden")
							}
						}

						return &fly.MachineLease{Status: "success", Data: data}, nil
					},
					UncordonFunc: func(context.Context, string, string, string) error {
						ready.Add(1)

						return nil
					},
				}
				bg := &blueGreen{app: &flaps.App{Name: "app"}, flaps: client, io: ios, colorize: ios.ColorScheme(), timeout: time.Minute,
					maxConcurrent: 2, uncordonRetryAttempts: 1, launchRetryAttempts: 3, launchLookupDelay: 500 * time.Millisecond, launchRetryDelay: 500 * time.Millisecond}
				for _, id := range []string{"first", "second"} {
					m := &fly.Machine{ID: id, Version: "old", LeaseNonce: id + "-nonce"}
					bg.blueMachines = append(bg.blueMachines, &machineUpdateEntry{leasableMachine: machine.NewLeasableMachine(client, ios, "app", m, false)})
				}
				input := &fly.LaunchMachineInput{Config: cfg}
				m, err := bg.launchGreenMachineWithRetry(t.Context(), input, "launch")
				require.NoError(t, err)
				bg.greenMachines = machineUpdateEntries{{leasableMachine: machine.NewLeasableMachine(client, ios, "app", m, false), launchInput: input}}
				err = bg.MarkGreenMachinesAsReadyForTraffic(t.Context())
				if tc == "held" || tc == "early lookup" {
					require.NoError(t, err)
					require.EqualValues(t, 1, ready.Load())
					if tc == "held" {
						require.EqualValues(t, 2, reads.Load())
					} else {
						require.Zero(t, reads.Load())
					}
				} else {
					require.Error(t, err)
					require.NotErrorIs(t, err, context.Canceled)
					require.Zero(t, ready.Load())
					rollbackErr := bg.Rollback(t.Context(), ErrMarkReadyForTraffic)
					switch tc {
					case "green updated", "green uncordoned", "tag removed", "green deleted":
						require.Error(t, rollbackErr)
						require.Empty(t, destroyed)
					default:
						require.NoError(t, rollbackErr)
						require.Equal(t, []string{"green"}, destroyed)
					}
				}
			})
		})
	}
}

func TestGreenLaunchRollbackAfterPartialCutover(t *testing.T) {
	var destroyed []string
	greens := map[string]*fly.Machine{}
	client := &mock.FlapsClient{
		UncordonFunc: func(_ context.Context, _, id, _ string) error {
			if id == "second" {
				return errors.New("uncordon failed")
			}
			return nil
		},
		GetFunc: func(_ context.Context, _, id string) (*fly.Machine, error) {
			current := *greens[id]
			current.Cordoned = id == "second"
			return &current, nil
		},
		DestroyFunc: func(_ context.Context, _ string, input fly.RemoveMachineInput, _ string) error {
			destroyed = append(destroyed, input.ID)
			return nil
		},
	}
	bg := newBlueGreenStrategy(client, 0)
	defer bg.ctrlcHook.Done()
	bg.launchTimedOut.Store(true)
	bg.uncordonRetryAttempts = 1
	for _, id := range []string{"first", "second"} {
		cfg := &fly.MachineConfig{Metadata: map[string]string{flyctlBGLaunchIDMetadataKey: id}}
		greens[id] = &fly.Machine{ID: id, Version: "v1", Cordoned: true, Config: cfg}
		bg.greenMachines = append(bg.greenMachines, &machineUpdateEntry{
			leasableMachine: machine.NewLeasableMachine(client, bg.io, "app", greens[id], false),
			launchInput:     &fly.LaunchMachineInput{Config: cfg},
		})
	}
	require.Error(t, bg.MarkGreenMachinesAsReadyForTraffic(t.Context()))
	require.ErrorContains(t, bg.Rollback(t.Context(), ErrMarkReadyForTraffic), "first")
	require.Equal(t, []string{"second"}, destroyed)
}

func TestBlueGreenAbortDuringLeaseRelease(t *testing.T) {
	client := &mock.FlapsClient{}
	bg := newBlueGreenStrategy(client, 1)
	bg.aborted = make(chan struct{})
	var green fly.Machine
	client.LaunchFunc = func(_ context.Context, _ string, in fly.LaunchMachineInput) (*fly.Machine, error) {
		green = fly.Machine{ID: "green", Version: "v1", LeaseNonce: "lease", Cordoned: true, Config: in.Config}
		return &green, nil
	}
	client.ReleaseLeaseFunc = func(ctx context.Context, _, _, _ string) error {
		close(bg.aborted)
		<-ctx.Done()
		assert.ErrorIs(t, ctx.Err(), context.Canceled)

		return ctx.Err()
	}
	client.GetFunc = func(context.Context, string, string) (*fly.Machine, error) {
		changed := green
		changed.Version = "v2"
		return &changed, nil
	}
	client.DestroyFunc = func(context.Context, string, fly.RemoveMachineInput, string) error {
		t.Fatal("destroyed a changed green")
		return nil
	}
	bg.rollbackLog.canDeleteGreenMachines = true
	err := bg.Deploy(t.Context())
	require.ErrorIs(t, err, ErrAborted)
	require.ErrorContains(t, bg.Rollback(t.Context(), err), "green machine green changed")
}

func TestBlueGreenRollbackFindsUnconfirmedLaunch(t *testing.T) {
	for _, tc := range []string{
		"abort POST", "abort lookup", "late", "visible after a minute", "lookup raced abort",
		"duplicate", "changed", "serving", "original", "missing", "caller canceled", "stalled list",
		"changed tag", "rejected", "changed after abort", "incomplete",
	} {
		t.Run(tc, func(t *testing.T) {
			client := &mock.FlapsClient{}
			bg := newBlueGreenStrategy(client, 1)
			defer bg.ctrlcHook.Done()
			bg.timestamp = "deployment"
			synctest.Test(t, func(t *testing.T) {
				bg.aborted = make(chan struct{})
				bg.timeout = time.Minute
				bg.launchLookupDelay = 500 * time.Millisecond
				bg.launchRetryDelay = 500 * time.Millisecond
				var postEnd time.Time
				var posted fly.Machine
				var posts, reads int
				var rollback bool
				var destroyed []string
				client.LaunchFunc = func(ctx context.Context, _ string, input fly.LaunchMachineInput) (*fly.Machine, error) {
					posts++
					posted = fly.Machine{ID: "new", Version: "v1", Cordoned: true, Config: input.Config, LeaseNonce: "foreign"}
					if tc == "rejected" {
						return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusUnprocessableEntity, OriginalError: errors.New("invalid")}
					}
					switch tc {
					case "late", "visible after a minute", "abort lookup", "lookup raced abort", "changed after abort":
					default:
						close(bg.aborted)
					}
					<-ctx.Done()
					postEnd = time.Now()

					return nil, ctx.Err()
				}
				client.ListFunc = func(ctx context.Context, _, _ string) ([]*fly.Machine, error) {
					if tc == "visible after a minute" && time.Since(postEnd) < 61*time.Second {
						return nil, nil
					}
					if !rollback {
						if tc != "late" {
							close(bg.aborted)
						}
						<-ctx.Done()
						if tc == "lookup raced abort" || tc == "changed after abort" {
							first := posted
							return []*fly.Machine{&first}, nil
						}

						return nil, ctx.Err()
					}
					reads++
					switch tc {
					case "stalled list":
						<-ctx.Done()
						return nil, ctx.Err()
					case "missing":
						return nil, nil
					case "late":
						if reads == 1 {
							return nil, nil
						}
					case "duplicate":
						other := posted
						other.ID = "clone"
						other.IncompleteConfig, other.Config = other.Config, nil
						return []*fly.Machine{&posted, &other}, nil
					case "incomplete":
						posted.IncompleteConfig, posted.Config = posted.Config, nil
					case "original":
						posted.ID = bg.blueMachines[0].leasableMachine.Machine().ID
					case "serving":
						posted.Cordoned = false
					case "changed after abort":
						posted.Version = "v2"
					}

					return []*fly.Machine{&posted}, nil
				}
				client.GetFunc = func(ctx context.Context, _, id string) (*fly.Machine, error) {
					require.NoError(t, ctx.Err())
					require.Equal(t, posted.ID, id)
					current := posted
					if tc == "changed" {
						current.Version = "v2"
					}
					if tc == "changed tag" {
						current.Config = &fly.MachineConfig{Metadata: map[string]string{flyctlBGLaunchIDMetadataKey: posted.Config.Metadata[flyctlBGLaunchIDMetadataKey]}}
					}

					return &current, nil
				}
				client.DestroyFunc = func(ctx context.Context, _ string, input fly.RemoveMachineInput, nonce string) error {
					require.NoError(t, ctx.Err())
					require.Empty(t, nonce)
					destroyed = append(destroyed, input.ID)

					return nil
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				err := bg.Deploy(ctx)
				require.ErrorIs(t, err, ErrCreateGreenMachine)
				switch tc {
				case "rejected":
					require.ErrorContains(t, err, "invalid")
				case "late", "visible after a minute":
					require.ErrorIs(t, err, context.DeadlineExceeded)
				default:
					require.ErrorIs(t, err, ErrAborted)
				}
				if tc == "caller canceled" {
					cancel()
				}
				rollback = true
				start := time.Now()
				err = bg.Rollback(ctx, err)
				require.Equal(t, 1, posts)
				budget := 10 * time.Second
				if tc == "visible after a minute" {
					budget = 20 * time.Second
				}
				require.LessOrEqual(t, time.Since(start), budget)
				switch tc {
				case "rejected":
					require.NoError(t, err)
					require.Zero(t, reads)
					require.Empty(t, destroyed)
				case "abort POST", "abort lookup", "late", "lookup raced abort", "visible after a minute":
					require.NoError(t, err)
					require.Equal(t, []string{"new"}, destroyed)
				default:
					require.Error(t, err)
					require.Empty(t, destroyed)
					if tc == "caller canceled" {
						require.ErrorIs(t, err, context.Canceled)
						require.Zero(t, reads)
					}
					if tc == "missing" || tc == "stalled list" {
						require.ErrorContains(t, err, posted.Config.Metadata[flyctlBGLaunchIDMetadataKey])
					}
				}
			})
		})
	}
}

// Both workers lose their responses. Only one error reaches Rollback, but
// one inventory read should recover both launches.
func TestBlueGreenRollbackBatchesCanceledCreates(t *testing.T) {
	client := &mock.FlapsClient{}
	bg := newBlueGreenStrategy(client, 6)
	defer bg.ctrlcHook.Done()
	bg.aborted = make(chan struct{})
	pending := make(chan *fly.Machine, 6)
	var posts atomic.Int32
	client.LaunchFunc = func(ctx context.Context, _ string, input fly.LaunchMachineInput) (*fly.Machine, error) {
		n := posts.Add(1)
		pending <- &fly.Machine{ID: fmt.Sprintf("green-%d", n), Version: "v1", Cordoned: true, Config: input.Config}
		if n == 2 {
			close(bg.aborted)
		}
		<-ctx.Done()

		return nil, ctx.Err()
	}
	var reads int
	var deleted []string
	greens := map[string]*fly.Machine{}
	client.ListFunc = func(context.Context, string, string) ([]*fly.Machine, error) {
		reads++
		return []*fly.Machine{greens["green-1"], greens["green-2"]}, nil
	}
	client.GetFunc = func(_ context.Context, _, id string) (*fly.Machine, error) {
		return greens[id], nil
	}
	client.DestroyFunc = func(_ context.Context, _ string, input fly.RemoveMachineInput, _ string) error {
		deleted = append(deleted, input.ID)
		return nil
	}
	err := bg.Deploy(t.Context())
	require.ErrorIs(t, err, ErrAborted)
	require.EqualValues(t, 2, posts.Load())
	close(pending)
	for m := range pending {
		greens[m.ID] = m
	}
	require.NoError(t, bg.Rollback(t.Context(), err))
	require.ElementsMatch(t, []string{"green-1", "green-2"}, deleted)
	require.Equal(t, 1, reads)
}
