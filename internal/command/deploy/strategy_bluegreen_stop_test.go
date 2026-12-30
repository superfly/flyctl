package deploy

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/go-multierror"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
	"go.opentelemetry.io/otel/attribute"
)

func TestBlueGreenWaitForSlowStopWithoutRestart(t *testing.T) {
	testBlueGreenSlowStop(t, func(context.Context) error {
		time.Sleep(time.Minute)
		return &flaps.FlapsError{ResponseStatusCode: http.StatusRequestTimeout, OriginalError: errors.New("deadline_exceeded: machine failed to reach desired state, stopped, currently stopping")}
	})
}

func TestBlueGreenRetriesStalledStopWait(t *testing.T) {
	testBlueGreenSlowStop(t, func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
}

func testBlueGreenSlowStop(t *testing.T, firstWait func(context.Context) error) {
	t.Helper()
	// Give the replacement a distinct ID and a launch lease.
	client := &mockFlapsClient{nextMachineID: 1, leases: map[string]struct{}{"2": {}}}
	bg := newBlueGreenStrategy(client, 1)
	bg.timeout = 5 * time.Minute
	m := bg.blueMachines[0].leasableMachine.Machine()
	m.State = fly.MachineStateStarted
	m.Config = &fly.MachineConfig{Restart: &fly.MachineRestart{Policy: fly.MachineRestartPolicyNo}}
	synctest.Test(t, func(t *testing.T) {
		var start time.Time
		calls := 0
		waits := &mock.FlapsClient{}
		waits.WaitFunc = func(ctx context.Context, _, id string, _ ...flaps.WaitOption) error {
			if id != m.ID {
				return nil
			}
			calls++
			if calls == 1 {
				start = time.Now()
				return firstWait(ctx)
			}
			time.Sleep(time.Until(start.Add(71 * time.Second)))

			return ctx.Err()
		}
		ctx := flapsutil.NewContextWithClient(t.Context(), waits)
		require.NoError(t, bg.Deploy(ctx))
		require.Len(t, client.destroyCalls, 1)
		require.Equal(t, m.ID, client.destroyCalls[0].input.ID)
		require.Equal(t, 2, calls)
		require.GreaterOrEqual(t, time.Since(start), 71*time.Second)
	})
}

func TestBlueGreenStopConfirmation(t *testing.T) {
	// The last poll reports the stop ten seconds after the default wait.
	const confirmed = 310 * time.Second
	for _, tc := range []struct {
		name        string
		old, green  string
		wait        *time.Duration
		configWait  *fly.Duration
		refused     bool
		wantElapsed time.Duration
		wantDestroy bool
	}{
		{name: "old shutdown", old: "5m", green: "5s", wantElapsed: confirmed, wantDestroy: true},
		{name: "green only", old: "5s", green: "5m", wantElapsed: 5 * time.Minute},
		{name: "explicit wait", old: "5m", green: "5m", wait: new(5 * time.Minute), wantElapsed: 5 * time.Minute},
		{name: "configured wait", old: "5m", green: "5m", configWait: fly.MustParseDuration("5m"), wantElapsed: 5 * time.Minute},
		{name: "late refusal", old: "5m", green: "5s", refused: true, wantElapsed: confirmed},
		{name: "at deadline", old: "4m55s", green: "5s", wantElapsed: confirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &mockFlapsClient{nextMachineID: 1, leases: map[string]struct{}{"2": {}}, enforceLeases: true}
			fixture := newBlueGreenStrategy(client, 1)
			fixture.ctrlcHook.Done()
			entry := fixture.blueMachines[0]
			m := entry.leasableMachine.Machine()
			m.State = fly.MachineStateStarted
			m.Config = &fly.MachineConfig{StopConfig: &fly.StopConfig{Timeout: fly.MustParseDuration(tc.old)}}
			entry.launchInput.Config.StopConfig = &fly.StopConfig{Timeout: fly.MustParseDuration(tc.green)}
			ctx := iostreams.NewContext(t.Context(), fixture.io)
			ctx = appconfig.WithConfig(ctx, &appconfig.Config{
				AppName: fixture.app.Name, Deploy: &appconfig.Deploy{Strategy: "bluegreen", WaitTimeout: tc.configWait},
			})
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				ListFlyAppsMachinesFunc: func(context.Context, string) ([]*fly.Machine, *fly.Machine, error) {
					return []*fly.Machine{m}, nil, nil
				},
			})
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
				CreateReleaseFunc: func(context.Context, uiex.CreateReleaseRequest) (*uiex.Release, error) {
					return &uiex.Release{}, nil
				},
			})
			deployment, err := NewMachineDeployment(ctx, MachineDeploymentArgs{
				App: fixture.app, DeploymentImage: "example", DeployRetries: 1, WaitTimeout: tc.wait,
			})
			require.NoError(t, err)
			md := deployment.(*machineDeployment)
			md.flapsClient = client
			md.machineSet = machine.NewMachineSetFromLeasableMachines(entry.leasableMachine)
			synctest.Test(t, func(t *testing.T) {
				var start time.Time
				waits := &mock.FlapsClient{WaitFunc: func(ctx context.Context, _, id string, _ ...flaps.WaitOption) error {
					if id != m.ID {
						return nil
					}
					if start.IsZero() {
						start = time.Now()
					}
					remaining := confirmed - time.Since(start)
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(min(time.Minute, remaining)):
					}
					if remaining > time.Minute {
						return &flaps.FlapsError{ResponseStatusCode: http.StatusRequestTimeout, OriginalError: errors.New("still stopping")}
					}
					if tc.refused {
						return &flaps.FlapsError{ResponseStatusCode: http.StatusBadRequest, OriginalError: errors.New("invalid wait")}
					}

					return nil
				}}
				err := md.updateExistingMachines(flapsutil.NewContextWithClient(t.Context(), waits), fixture.blueMachines)
				require.Equal(t, tc.wantElapsed, time.Since(start))
				if tc.wantDestroy {
					require.NoError(t, err)
					require.Len(t, client.destroyCalls, 1)
					require.Equal(t, m.ID, client.destroyCalls[0].input.ID)
				} else {
					require.ErrorContains(t, err, ErrWaitTimeout.Error())
					require.Empty(t, client.destroyCalls)
				}
			})
		})
	}
}

func TestBlueGreenStopAtCallerDeadline(t *testing.T) {
	client := &mockFlapsClient{}
	bg := newBlueGreenStrategy(client, 1)
	defer bg.ctrlcHook.Done()
	synctest.Test(t, func(t *testing.T) {
		waits := &mock.FlapsClient{WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error {
			time.Sleep(time.Second)

			return nil
		}}
		ctx := flapsutil.NewContextWithClient(t.Context(), waits)
		parent := cleanupDeadlineContext{ctx, time.Now().Add(time.Second)}
		require.ErrorIs(t, bg.tearDownBlueMachines(parent, 0), context.DeadlineExceeded)
		require.Empty(t, client.destroyCalls)
	})
}

func TestBlueGreenStopTimeoutPreventsDestroy(t *testing.T) {
	client := &mockFlapsClient{nextMachineID: 1, leases: map[string]struct{}{"2": {}}}
	bg := newBlueGreenStrategy(client, 1)
	blueID := bg.blueMachines[0].leasableMachine.Machine().ID
	synctest.Test(t, func(t *testing.T) {
		waits := &mock.FlapsClient{WaitFunc: func(ctx context.Context, _, id string, _ ...flaps.WaitOption) error {
			if id != blueID {
				return nil
			}
			<-ctx.Done()

			return ctx.Err()
		}}
		err := bg.Deploy(flapsutil.NewContextWithClient(t.Context(), waits))
		require.Empty(t, client.destroyCalls)
		require.ErrorIs(t, err, ErrWaitTimeout)
		require.ErrorIs(t, err, ErrWaitForStoppedState)
	})
}

func TestBlueGreenStopWaitEndsWorkers(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"timeout", ErrWaitTimeout},
		{"abort", ErrAborted},
		{"cancel", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &mock.FlapsClient{}
			bg := newBlueGreenStrategy(client, 2)
			defer bg.ctrlcHook.Done()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				bg.aborted = make(chan struct{})
				started := make(chan struct{}, 2)
				ended := make(chan struct{}, 2)
				client.WaitFunc = func(ctx context.Context, _ string, _ string, _ ...flaps.WaitOption) error {
					started <- struct{}{}
					<-ctx.Done()
					ended <- struct{}{}
					return ctx.Err()
				}
				go func() {
					<-started
					<-started
					switch tc.name {
					case "abort":
						close(bg.aborted)
					case "cancel":
						cancel()
					}
				}()
				err := bg.WaitForBlueMachinesToBeStopped(flapsutil.NewContextWithClient(ctx, client))
				require.ErrorIs(t, err, tc.want)
				synctest.Wait()
				require.Len(t, ended, 2)
			})
		})
	}
}

func TestBlueGreenStopWaitKeepsIndividualFailures(t *testing.T) {
	client := &mock.FlapsClient{WaitFunc: func(_ context.Context, _, id string, _ ...flaps.WaitOption) error {
		if id == "1" {
			return nil
		}
		return &flaps.FlapsError{ResponseStatusCode: http.StatusBadRequest, OriginalError: errors.New("invalid wait")}
	}}
	bg := newBlueGreenStrategy(client, 3)
	defer bg.ctrlcHook.Done()
	err := bg.WaitForBlueMachinesToBeStopped(flapsutil.NewContextWithClient(t.Context(), client))
	var failures *multierror.Error
	require.ErrorAs(t, err, &failures)
	require.Len(t, failures.Errors, 2)
	require.ErrorContains(t, err, "failed to stop machine 2")
	require.ErrorContains(t, err, "failed to stop machine 3")
}

// Ensure a stalled stop is counted separately from a failed wait and a skipped host.
func TestBlueGreenStopWaitProgress(t *testing.T) {
	recorder := recordReadinessSpans(t)
	var release chan struct{}
	client := &mock.FlapsClient{WaitFunc: func(ctx context.Context, _, id string, _ ...flaps.WaitOption) error {
		if id == "1" {
			return &flaps.FlapsError{ResponseStatusCode: http.StatusBadRequest, OriginalError: errors.New("invalid wait")}
		}
		// Hold the response until the coordinator has recorded the timeout.
		<-release

		return ctx.Err()
	}}
	bg := newBlueGreenStrategy(client, 3)
	defer bg.ctrlcHook.Done()
	bg.timeout = 3 * time.Second
	bg.blueMachines[2].leasableMachine.Machine().HostStatus = "unreachable"
	synctest.Test(t, func(t *testing.T) {
		release = make(chan struct{})
		defer close(release)
		err := bg.WaitForBlueMachinesToBeStopped(flapsutil.NewContextWithClient(t.Context(), client))
		require.ErrorIs(t, err, ErrWaitTimeout)
	})
	for _, span := range recorder.Ended() {
		if span.Name() == "blue_machines_stop_wait" {
			require.Subset(t, span.Attributes(), []attribute.KeyValue{
				attribute.String("bluegreen.wait.outcome", "timeout"),
				attribute.Int64("bluegreen.wait.timeout_ms", 3000),
				attribute.Int("bluegreen.wait.pending", 1),
				attribute.Int("bluegreen.wait.skipped", 1),
				attribute.Int("bluegreen.wait.failed", 1),
			})

			return
		}
	}
	t.Fatal("no stop wait span")
}

// Ensure the first failed green wait is not also counted as outstanding.
func TestBlueGreenStartWaitRefusal(t *testing.T) {
	recorder := recordReadinessSpans(t)
	client := &mock.FlapsClient{WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error {
		return &flaps.FlapsError{ResponseStatusCode: http.StatusBadRequest, OriginalError: errors.New("invalid wait")}
	}}
	bg := newBlueGreenStrategy(client, 1)
	defer bg.ctrlcHook.Done()
	bg.greenMachines = bg.blueMachines
	synctest.Test(t, func(t *testing.T) {
		err := bg.WaitForGreenMachinesToBeStarted(flapsutil.NewContextWithClient(t.Context(), client))
		require.ErrorContains(t, err, "invalid wait")
	})
	for _, span := range recorder.Ended() {
		if span.Name() == "green_machines_start_wait" {
			require.Subset(t, span.Attributes(), []attribute.KeyValue{
				attribute.String("bluegreen.wait.outcome", "error"), attribute.Int("bluegreen.wait.failed", 1), attribute.Int("bluegreen.wait.pending", 0),
			})

			return
		}
	}
	t.Fatal("no start wait span")
}

// Ensure a worker deadline and the coordinator timer report the same outcome.
func TestBlueGreenWorkerTimeout(t *testing.T) {
	require.Equal(t, "timeout", blueGreenWaitOutcome(machine.WaitTimeoutErr{}))
	require.Equal(t, blueGreenWaitOutcome(ErrWaitTimeout), blueGreenWaitOutcome(machine.WaitTimeoutErr{}))
}

// Ensure cancellation leaves the interrupted green wait pending instead of reporting a refusal.
func TestBlueGreenStartCancellation(t *testing.T) {
	recorder := recordReadinessSpans(t)
	client := &mock.FlapsClient{}
	bg := newBlueGreenStrategy(client, 1)
	defer bg.ctrlcHook.Done()
	bg.greenMachines = bg.blueMachines
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, bg.WaitForGreenMachinesToBeStarted(flapsutil.NewContextWithClient(ctx, client)), context.Canceled)
	})
	for _, span := range recorder.Ended() {
		if span.Name() == "green_machines_start_wait" {
			require.Subset(t, span.Attributes(), []attribute.KeyValue{
				attribute.String("bluegreen.wait.outcome", "canceled"), attribute.Int("bluegreen.wait.failed", 0), attribute.Int("bluegreen.wait.pending", 1),
			})

			return
		}
	}
	t.Fatal("no start wait span")
}
