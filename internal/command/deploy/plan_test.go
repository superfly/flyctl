package deploy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/statuslogger"
	"github.com/superfly/flyctl/iostreams"
)

func TestCompareConfig(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Test that two identical configs are equal
	config1 := &fly.MachineConfig{
		Image: "image1",
		Metadata: map[string]string{
			"fly_flyctl_version": "v1",
		},
	}
	config2 := &fly.MachineConfig{
		Image: "image1",
		Metadata: map[string]string{
			"fly_flyctl_version": "v1",
		},
	}

	assert.True(t, compareConfigs(ctx, config1, config2))

	// Test that fly_flyctl_version is ignored
	config2.Metadata["fly_flyctl_version"] = "v2"
	assert.True(t, compareConfigs(ctx, config1, config2))

	// A fresh update ID alone does not warrant an update.
	config2.Metadata[deployUpdateIDMetadataKey] = "new-id"
	assert.True(t, compareConfigs(ctx, config1, config2))

	// Test that different images are not equal
	config2.Image = "image2"
	assert.False(t, compareConfigs(ctx, config1, config2))
}

func TestAppState(t *testing.T) {
	t.Parallel()

	machines := []*fly.Machine{
		{
			ID:    "machine1",
			State: "started",
		},
		{
			ID:    "machine2",
			State: "started",
		},
	}

	flapsClient := &mock.FlapsClient{
		ListFunc: func(ctx context.Context, appName, state string) ([]*fly.Machine, error) {
			return machines, nil
		},
	}

	ctx := context.Background()
	md := &machineDeployment{
		flapsClient: flapsClient,
		app:         &flaps.App{Name: "test-app"},
	}
	appState, error := md.appState(ctx, nil)
	assert.NoError(t, error)

	assert.Equal(t, appState.Machines, machines)

}

func TestUpdateMachineConfig(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ctx = withQuietIOStreams(ctx)

	oldMachine := &fly.Machine{
		ID:         "machine1",
		HostStatus: fly.HostStatusOk,
		Config: &fly.MachineConfig{
			Image: "image1",
			Metadata: map[string]string{
				"fly_flyctl_version": "v1",
			},
		},
		LeaseNonce: "hi",
	}
	newMachineConfig := &fly.MachineConfig{
		Image: "image1",
		Metadata: map[string]string{
			"fly_flyctl_version": "v1",
		},
	}

	statuslogger := statuslogger.Create(ctx, 1, false)
	sl := statuslogger.Line(0)

	badFlapsClient := &mock.FlapsClient{
		UpdateFunc: func(ctx context.Context, appName string, builder fly.LaunchMachineInput, nonce string) (out *fly.Machine, err error) {
			return nil, assert.AnError
		},
	}
	md := &machineDeployment{
		flapsClient: badFlapsClient,
		io:          iostreams.FromContext(ctx),
		app: &flaps.App{
			Name: "myapp",
		},
		appConfig: &appconfig.Config{AppName: "myapp"},
	}
	_, err := md.updateMachineConfig(ctx, oldMachine, newMachineConfig, sl, false, false)
	// updating a config with the same config should result in a noop, and shouldn't even use flaps
	assert.NoError(t, err)

	// A matching update ID identifies the submitted update after Flaps resolves defaults.
	newMachineConfig.Metadata[deployUpdateIDMetadataKey] = "applied-id"
	oldMachine.Config.Metadata[deployUpdateIDMetadataKey] = "applied-id"
	oldMachine.Config.Restart = &fly.MachineRestart{Policy: fly.MachineRestartPolicyOnFailure, MaxRetries: 10}
	machine, err := md.updateMachineConfig(ctx, oldMachine, newMachineConfig, sl, false, false)
	assert.NoError(t, err)
	assert.Same(t, oldMachine, machine)

	// An older ID cannot suppress a genuine config change.
	newMachineConfig.Metadata[deployUpdateIDMetadataKey] = "new-id"
	_, err = md.updateMachineConfig(ctx, oldMachine, newMachineConfig, sl, false, false)
	assert.ErrorIs(t, err, assert.AnError)

	destroyedMachine := false
	// recreate machines when we specify that
	flapsClient := &mock.FlapsClient{
		DestroyFunc: func(ctx context.Context, appName string, input fly.RemoveMachineInput, nonce string) (err error) {
			destroyedMachine = true

			return nil
		},
		UpdateFunc: func(ctx context.Context, appName string, builder fly.LaunchMachineInput, nonce string) (out *fly.Machine, err error) {
			return &fly.Machine{
				ID:         builder.ID,
				HostStatus: fly.HostStatusOk,
				Config:     builder.Config,
			}, nil
		},
		LaunchFunc: func(ctx context.Context, appName string, builder fly.LaunchMachineInput) (out *fly.Machine, err error) {
			return &fly.Machine{
				ID:         "replacement",
				State:      fly.MachineStateStopped,
				LeaseNonce: "replacement-lease",
				HostStatus: fly.HostStatusOk,
				Config:     builder.Config,
			}, nil
		},

		WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error { return nil },
		StartFunc: func(context.Context, string, string, string) (*fly.MachineStartResponse, error) {
			return &fly.MachineStartResponse{}, nil
		},
		UncordonFunc: func(context.Context, string, string, string) error { return nil },
		ReleaseLeaseFunc: func(ctx context.Context, appName, machineID, nonce string) error {
			return nil
		},
	}

	newMachineConfig.Image = "image2"
	md.flapsClient = flapsClient

	// ensure that we're actually creating a new machine when we replace it
	machine, err = md.updateMachineConfig(ctx, oldMachine, newMachineConfig, sl, true, false)
	assert.NoError(t, err)
	assert.Equal(t, machine.Config, newMachineConfig)
	assert.Equal(t, "replacement", machine.ID)
	assert.True(t, destroyedMachine)

	// just a regular machine update
	machine, err = md.updateMachineConfig(ctx, oldMachine, newMachineConfig, sl, false, false)
	assert.NoError(t, err)
	assert.NotNil(t, machine)
	assert.Equal(t, machine.Config, newMachineConfig)
}

func TestSkipLaunch(t *testing.T) {
	t.Parallel()

	noStandbys := &fly.MachineConfig{Image: "image"}
	standby := &fly.MachineConfig{Image: "image", Standbys: []string{"other"}}

	cases := []struct {
		name    string
		machine *fly.Machine
		config  *fly.MachineConfig
		want    bool // true = skip launch (leave stopped)
	}{
		{"new machine (nil) launches", nil, noStandbys, false},
		{"started stays started", &fly.Machine{State: "started"}, noStandbys, false},
		{"starting launches", &fly.Machine{State: "starting"}, noStandbys, false},
		{"failed launches", &fly.Machine{State: "failed"}, noStandbys, false},
		{"stopped stays stopped", &fly.Machine{State: "stopped"}, noStandbys, true},
		{"suspended stays stopped", &fly.Machine{State: "suspended"}, noStandbys, true},
		{"standby stays stopped", &fly.Machine{State: "stopped"}, standby, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, shouldSkipLaunch(tc.machine, tc.config))
		})
	}
}

func withQuietIOStreams(ctx context.Context) context.Context {
	ios, _, _, _ := iostreams.Test()

	return iostreams.NewContext(ctx, ios)
}

func TestUpdateMachines(t *testing.T) {
	t.Parallel()

	ctx := withQuietIOStreams(context.Background())

	oldMachines := []*fly.Machine{
		{
			ID:         "machine1",
			State:      "started",
			HostStatus: fly.HostStatusOk,
			Config: &fly.MachineConfig{
				Image: "image1",
			},
		},
		{
			ID:         "machine2",
			State:      "started",
			HostStatus: fly.HostStatusOk,
			Config: &fly.MachineConfig{
				Image: "image1",
			},
		},
		{
			ID:         "machine3",
			State:      "started",
			HostStatus: fly.HostStatusUnreachable,
			IncompleteConfig: &fly.MachineConfig{
				Image: "image1",
			},
		},
	}
	// Parallel deployments share healthChecksPassed by Machine ID. Give
	// each fixture its own IDs and clear its results between test runs.
	for _, m := range oldMachines {
		t.Cleanup(func() { healthChecksPassed.Delete(m.ID) })
	}
	newMachines := lo.Map(oldMachines, func(m *fly.Machine, _ int) *fly.Machine {
		return &fly.Machine{
			ID:         m.ID,
			State:      "started",
			HostStatus: fly.HostStatusOk,
			Config: &fly.MachineConfig{
				Image: "image2",
			},
		}
	})

	acquiredLeases := sync.Map{}

	flapsClient := &mock.FlapsClient{
		AcquireLeaseFunc: func(ctx context.Context, appName, machineID string, ttl *int) (*fly.MachineLease, error) {
			if _, ok := acquiredLeases.Load(machineID); ok {
				return nil, assert.AnError
			}
			acquiredLeases.Store(machineID, true)

			return &fly.MachineLease{
				Data: &fly.MachineLeaseData{
					Nonce: machineID + "nonce",
				},
			}, nil
		},
		ReleaseLeaseFunc: func(ctx context.Context, appName, machineID, nonce string) error {
			if _, loaded := acquiredLeases.LoadAndDelete(machineID); !loaded {
				t.Error("Release lease not found for machine:", machineID)
			}

			return nil
		},
		UpdateFunc: func(ctx context.Context, appName string, builder fly.LaunchMachineInput, nonce string) (out *fly.Machine, err error) {
			return &fly.Machine{
				ID:         builder.ID,
				Config:     builder.Config,
				State:      "started",
				HostStatus: fly.HostStatusOk,
			}, nil
		},
		LaunchFunc: func(ctx context.Context, appName string, builder fly.LaunchMachineInput) (out *fly.Machine, err error) {
			return &fly.Machine{
				ID:         builder.ID,
				Config:     builder.Config,
				State:      "stopped",
				HostStatus: fly.HostStatusOk,
			}, nil
		},
		UncordonFunc: func(context.Context, string, string, string) error {
			return nil
		},
		DestroyFunc: func(ctx context.Context, appName string, input fly.RemoveMachineInput, nonce string) (err error) {
			return nil
		},
		WaitFunc: func(ctx context.Context, appName string, machineID string, waitOpts ...flaps.WaitOption) (err error) {
			return nil
		},
		ListFunc: func(ctx context.Context, appName, state string) ([]*fly.Machine, error) {
			return oldMachines, nil
		},
		StartFunc: func(ctx context.Context, appName, machineID string, nonce string) (out *fly.MachineStartResponse, err error) {
			return &fly.MachineStartResponse{}, nil
		},
		GetFunc: func(ctx context.Context, appName, machineID string) (*fly.Machine, error) {
			newMachine, _ := lo.Find(newMachines, func(m *fly.Machine) bool {
				return m.ID == machineID
			})

			return newMachine, nil
		},
		GetProcessesFunc: func(ctx context.Context, appName, machineID string) (fly.MachinePsResponse, error) {
			return fly.MachinePsResponse{}, nil
		},
		RefreshLeaseFunc: func(ctx context.Context, appName, machineID string, ttl *int, nonce string) (*fly.MachineLease, error) {
			return &fly.MachineLease{
				Status: "success",
				Data: &fly.MachineLeaseData{
					Nonce: nonce,
				},
			}, nil
		},
	}

	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
	md := &machineDeployment{
		flapsClient: flapsClient,
		io:          iostreams.FromContext(ctx),
		app: &flaps.App{
			Name: "myapp",
		},
		appConfig:     &appconfig.Config{AppName: "myapp"},
		waitTimeout:   10 * time.Second,
		deployRetries: 5,
		deployRetryBackoff: func(int) time.Duration {
			return 0
		},
		maxUnavailable:  3,
		skipSmokeChecks: true,
	}

	oldAppState := &AppState{
		Machines: oldMachines,
	}
	newAppState := &AppState{
		Machines: newMachines,
	}
	settings := updateMachineSettings{
		pushForward:      true,
		skipHealthChecks: false,
		skipSmokeChecks:  true,
	}

	// Another deploy temporarily holds machine2 while this one gets machine1.
	acquiredLeases.Store("machine2", true)
	md.deployRetries = 0
	err := md.updateMachinesWRecovery(ctx, oldAppState, oldAppState, newAppState, nil, settings)
	if !assert.Error(t, err) {
		return
	}
	if _, held := acquiredLeases.Load("machine2"); !assert.True(t, held, "the other deploy must retain its lease") {
		return
	}
	acquiredLeases.Delete("machine2")
	// The following deploy has fresh Machine objects and no prior lease nonces.
	for _, m := range oldMachines {
		m.LeaseNonce = ""
	}
	err = md.updateMachinesWRecovery(ctx, oldAppState, oldAppState, newAppState, nil, settings)
	if !assert.NoError(t, err, "the next deploy should update both Machines") {
		return
	}
	md.deployRetries = 5

	acquiredLeases = sync.Map{}
	err = md.updateMachinesWRecovery(ctx, oldAppState, oldAppState, newAppState, nil, settings)
	assert.NoError(t, err)

	// let's make sure we retry deploys a few times
	numFailures := 0
	maxNumFailures := 3
	flapsClient.UpdateFunc = func(ctx context.Context, appName string, builder fly.LaunchMachineInput, nonce string) (out *fly.Machine, err error) {
		if builder.ID == "machine2" {
			numFailures++
			if numFailures < maxNumFailures {
				return nil, assert.AnError
			}
		}

		return &fly.Machine{
			ID:         builder.ID,
			Config:     builder.Config,
			State:      "started",
			HostStatus: fly.HostStatusOk,
		}, nil
	}
	acquiredLeases = sync.Map{}
	err = md.updateMachinesWRecovery(ctx, oldAppState, oldAppState, newAppState, nil, settings)
	assert.NoError(t, err)
	assert.Equal(t, 3, numFailures)

	numFailures = 0
	maxNumFailures = 10
	acquiredLeases = sync.Map{}
	err = md.updateMachinesWRecovery(ctx, oldAppState, oldAppState, newAppState, nil, settings)
	assert.Error(t, err)

	var sentUnrecoverable atomic.Bool
	// we only return a single unrecoverable error, but that's enough to fail the deploy
	flapsClient.UpdateFunc = func(ctx context.Context, appName string, builder fly.LaunchMachineInput, nonce string) (out *fly.Machine, err error) {
		if !sentUnrecoverable.Load() {
			sentUnrecoverable.Store(true)

			return nil, &unrecoverableError{err: assert.AnError}
		} else {
			return &fly.Machine{
				ID:         builder.ID,
				Config:     builder.Config,
				State:      "started",
				HostStatus: fly.HostStatusOk,
			}, nil
		}
	}
	acquiredLeases = sync.Map{}
	err = md.updateMachinesWRecovery(ctx, oldAppState, oldAppState, newAppState, nil, settings)
	assert.Error(t, err)
	var unrecoverableErr *unrecoverableError
	assert.ErrorAs(t, err, &unrecoverableErr)

	// A refused config is refused again, so send it only once.
	var refusals atomic.Int32
	flapsClient.UpdateFunc = func(ctx context.Context, appName string, builder fly.LaunchMachineInput, nonce string) (out *fly.Machine, err error) {
		if builder.ID == "machine2" {
			refusals.Add(1)

			return nil, &flaps.FlapsError{OriginalError: errors.New("invalid duration"), ResponseStatusCode: http.StatusUnprocessableEntity}
		}

		return &fly.Machine{
			ID:         builder.ID,
			Config:     builder.Config,
			State:      "started",
			HostStatus: fly.HostStatusOk,
		}, nil
	}
	acquiredLeases = sync.Map{}
	err = md.updateMachinesWRecovery(ctx, oldAppState, oldAppState, newAppState, nil, settings)
	assert.ErrorContains(t, err, "invalid duration")
	assert.EqualValues(t, 1, refusals.Load())
}

func TestUpdateMachinesRecoveryDoesNotRefreshVolumes(t *testing.T) {
	t.Parallel()

	ctx := withQuietIOStreams(context.Background())
	oldMachine := &fly.Machine{
		ID:         "volume-recovery-original",
		State:      "started",
		HostStatus: fly.HostStatusOk,
		Config: &fly.MachineConfig{
			Image:  "image1",
			Mounts: []fly.MachineMount{{Name: "data", Volume: "vol_data", Path: "/data"}},
		},
	}
	t.Cleanup(func() { healthChecksPassed.Delete(oldMachine.ID) })
	newMachine := &fly.Machine{
		ID:         "volume-recovery-original",
		State:      "started",
		HostStatus: fly.HostStatusOk,
		Config: &fly.MachineConfig{
			Image:  "image2",
			Mounts: []fly.MachineMount{{Name: "data", Volume: "vol_data", Path: "/data"}},
		},
	}

	var updateCalls atomic.Int32
	var getVolumesCalls atomic.Int32
	flapsClient := &mock.FlapsClient{
		AcquireLeaseFunc: func(context.Context, string, string, *int) (*fly.MachineLease, error) {
			return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: "nonce"}}, nil
		},
		ReleaseLeaseFunc: func(context.Context, string, string, string) error {
			return nil
		},
		RefreshLeaseFunc: func(_ context.Context, _, _ string, _ *int, _ string) (*fly.MachineLease, error) {
			return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: "nonce"}}, nil
		},
		UpdateFunc: func(_ context.Context, _ string, input fly.LaunchMachineInput, _ string) (*fly.Machine, error) {
			if updateCalls.Add(1) == 1 {
				return nil, assert.AnError
			}

			return &fly.Machine{ID: input.ID, State: "started", HostStatus: fly.HostStatusOk, Config: input.Config}, nil
		},
		WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error {
			return nil
		},
		StartFunc: func(context.Context, string, string, string) (*fly.MachineStartResponse, error) {
			return &fly.MachineStartResponse{}, nil
		},
		ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
			return []*fly.Machine{oldMachine}, nil
		},
		GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
			return newMachine, nil
		},
		GetProcessesFunc: func(context.Context, string, string) (fly.MachinePsResponse, error) {
			return fly.MachinePsResponse{}, nil
		},
		GetVolumesFunc: func(context.Context, string) ([]fly.Volume, error) {
			getVolumesCalls.Add(1)

			return nil, assert.AnError
		},
	}
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
	md := &machineDeployment{
		flapsClient: flapsClient,
		io:          iostreams.FromContext(ctx),
		app:         &flaps.App{Name: "myapp"},
		appConfig: &appconfig.Config{
			AppName: "myapp",
			Mounts:  []appconfig.Mount{{Source: "data", Destination: "/data"}},
		},
		waitTimeout:     10 * time.Second,
		deployRetries:   1,
		maxUnavailable:  1,
		skipSmokeChecks: true,
	}
	oldState := &AppState{Machines: []*fly.Machine{oldMachine}}
	newState := &AppState{Machines: []*fly.Machine{newMachine}}

	err := md.updateMachinesWRecovery(ctx, oldState, oldState, newState, nil, updateMachineSettings{
		pushForward:      true,
		skipHealthChecks: true,
		skipSmokeChecks:  true,
	})
	assert.NoError(t, err)
	assert.Equal(t, int32(2), updateCalls.Load())
	assert.Zero(t, getVolumesCalls.Load(), "deploy recovery must not refresh the obsolete client-side volume inventory")
}

// Ensure deploy recovery reports host capacity immediately when a volume pins the Machine to that host.
func TestUpdateMachinesRecoveryVolumeHostCapacity(t *testing.T) {
	t.Parallel()

	ctx := withQuietIOStreams(context.Background())
	mount := fly.MachineMount{Name: "data", Volume: "vol_data", Path: "/data"}
	oldMachine := &fly.Machine{
		ID:         t.Name(),
		State:      fly.MachineStateStarted,
		HostStatus: fly.HostStatusOk,
		Config:     &fly.MachineConfig{Image: "old", Mounts: []fly.MachineMount{mount}},
	}
	t.Cleanup(func() { healthChecksPassed.Delete(oldMachine.ID) })
	newMachine := *oldMachine
	newMachine.Config = &fly.MachineConfig{Image: "new", Mounts: []fly.MachineMount{mount}}
	oldState := &AppState{Machines: []*fly.Machine{oldMachine}}
	newState := &AppState{Machines: []*fly.Machine{&newMachine}}

	const capacityMessage = "aborted: could not reserve resource for machine: insufficient memory available to fulfill request on the current host"
	capacityErr := &flaps.FlapsError{
		OriginalError:      errors.New(capacityMessage),
		ResponseStatusCode: http.StatusConflict,
		ResponseBody:       []byte(`{"error":"` + capacityMessage + `"}`),
	}
	var updates, refreshes atomic.Int32
	client := &mock.FlapsClient{
		AcquireLeaseFunc: func(context.Context, string, string, *int) (*fly.MachineLease, error) {
			return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: "nonce"}}, nil
		},
		ReleaseLeaseFunc: func(context.Context, string, string, string) error { return nil },
		ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
			refreshes.Add(1)
			return oldState.Machines, nil
		},
		UpdateFunc: func(context.Context, string, fly.LaunchMachineInput, string) (*fly.Machine, error) {
			updates.Add(1)
			return nil, capacityErr
		},
	}
	md := &machineDeployment{
		flapsClient:       client,
		io:                iostreams.FromContext(ctx),
		app:               &flaps.App{Name: "test-app"},
		appConfig:         &appconfig.Config{AppName: "test-app", Mounts: []appconfig.Mount{{Source: "data", Destination: "/data"}}},
		maxUnavailable:    1,
		leaseTimeout:      time.Minute,
		leaseDelayBetween: time.Hour,
	}
	err := md.updateMachinesWRecovery(ctx, oldState, oldState, newState, nil, updateMachineSettings{pushForward: true})

	var apiErr *flaps.FlapsError
	require.ErrorAs(t, err, &apiErr)
	require.Same(t, capacityErr, apiErr)
	assert.Equal(t, int32(1), updates.Load())
	assert.Zero(t, refreshes.Load())
	assert.Contains(t, flyerr.GetErrorSuggestion(err), "attached volume")
}

// TestUpdateMachinesRecoveryAppStateError checks that when a machine update
// fails and re-reading the app state for the retry also fails, the deploy
// returns the error instead of panicking on the nil state (FLYCTL-3SB).
func TestUpdateMachinesRecoveryAppStateError(t *testing.T) {
	t.Parallel()

	ctx := withQuietIOStreams(context.Background())
	oldMachine := &fly.Machine{
		ID:         "app-state-recovery-original",
		State:      "started",
		HostStatus: fly.HostStatusOk,
		Config:     &fly.MachineConfig{Image: "image1"},
	}
	t.Cleanup(func() { healthChecksPassed.Delete(oldMachine.ID) })
	newMachine := &fly.Machine{
		ID:         "app-state-recovery-original",
		State:      "started",
		HostStatus: fly.HostStatusOk,
		Config:     &fly.MachineConfig{Image: "image2"},
	}

	listErr := errors.New("list machines: stream error: INTERNAL_ERROR")
	flapsClient := &mock.FlapsClient{
		AcquireLeaseFunc: func(context.Context, string, string, *int) (*fly.MachineLease, error) {
			return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: "nonce"}}, nil
		},
		ReleaseLeaseFunc: func(context.Context, string, string, string) error {
			return nil
		},
		RefreshLeaseFunc: func(_ context.Context, _, _ string, _ *int, _ string) (*fly.MachineLease, error) {
			return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: "nonce"}}, nil
		},
		UpdateFunc: func(context.Context, string, fly.LaunchMachineInput, string) (*fly.Machine, error) {
			return nil, assert.AnError
		},
		ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
			return nil, listErr
		},
		GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
			return newMachine, nil
		},
	}
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
	md := &machineDeployment{
		flapsClient:     flapsClient,
		io:              iostreams.FromContext(ctx),
		app:             &flaps.App{Name: "myapp"},
		appConfig:       &appconfig.Config{AppName: "myapp"},
		waitTimeout:     10 * time.Second,
		deployRetries:   1,
		maxUnavailable:  1,
		skipSmokeChecks: true,
	}
	oldState := &AppState{Machines: []*fly.Machine{oldMachine}}
	newState := &AppState{Machines: []*fly.Machine{newMachine}}

	var err error
	assert.NotPanics(t, func() {
		err = md.updateMachinesWRecovery(ctx, oldState, oldState, newState, nil, updateMachineSettings{
			pushForward:      true,
			skipHealthChecks: true,
			skipSmokeChecks:  true,
		})
	})
	assert.ErrorIs(t, err, listErr)
	assert.ErrorContains(t, err, "failed to get current app state")
}

// TestUpdateMachinesWithNewMachine verifies that deploying with a new machine
// (oldMachine=nil) doesn't panic when health checks need to run. This
// reproduces the nil pointer dereference that occurred when oldMachine.ID was
// accessed in updateMachineWChecks for a newly created machine.
func TestUpdateMachinesWithNewMachine(t *testing.T) {
	t.Parallel()

	ctx := withQuietIOStreams(context.Background())

	// Old state has one machine; new state adds a second machine that doesn't
	// exist in the old state, producing a pairing with oldMachine=nil.
	oldMachines := []*fly.Machine{
		{
			ID:         "scale-up-original",
			State:      "started",
			HostStatus: fly.HostStatusOk,
			Config: &fly.MachineConfig{
				Image: "image1",
			},
		},
	}

	newMachines := []*fly.Machine{
		{
			ID:         "scale-up-original",
			State:      "started",
			HostStatus: fly.HostStatusOk,
			Config: &fly.MachineConfig{
				Image: "image2",
			},
		},
		{
			ID:         "scale-up-new",
			State:      "started",
			Region:     "iad",
			HostStatus: fly.HostStatusOk,
			Config: &fly.MachineConfig{
				Image: "image2",
			},
		},
	}

	for _, m := range newMachines {
		t.Cleanup(func() { healthChecksPassed.Delete(m.ID) })
	}

	acquiredLeases := sync.Map{}

	flapsClient := &mock.FlapsClient{
		AcquireLeaseFunc: func(ctx context.Context, appName, machineID string, ttl *int) (*fly.MachineLease, error) {
			if _, ok := acquiredLeases.Load(machineID); ok {
				return nil, assert.AnError
			}
			acquiredLeases.Store(machineID, true)

			return &fly.MachineLease{
				Data: &fly.MachineLeaseData{
					Nonce: machineID + "nonce",
				},
			}, nil
		},
		ReleaseLeaseFunc: func(ctx context.Context, appName, machineID, nonce string) error {
			acquiredLeases.Delete(machineID)

			return nil
		},
		UpdateFunc: func(ctx context.Context, appName string, builder fly.LaunchMachineInput, nonce string) (out *fly.Machine, err error) {
			return &fly.Machine{
				ID:         builder.ID,
				Config:     builder.Config,
				State:      "started",
				HostStatus: fly.HostStatusOk,
			}, nil
		},
		LaunchFunc: func(ctx context.Context, appName string, builder fly.LaunchMachineInput) (out *fly.Machine, err error) {
			return &fly.Machine{
				ID:         "created-machine",
				Config:     builder.Config,
				State:      "started",
				HostStatus: fly.HostStatusOk,
			}, nil
		},
		DestroyFunc: func(ctx context.Context, appName string, input fly.RemoveMachineInput, nonce string) (err error) {
			return nil
		},
		WaitFunc: func(ctx context.Context, appName string, machineID string, waitOpts ...flaps.WaitOption) (err error) {
			return nil
		},
		ListFunc: func(ctx context.Context, appName, state string) ([]*fly.Machine, error) {
			return oldMachines, nil
		},
		StartFunc: func(ctx context.Context, appName, machineID string, nonce string) (out *fly.MachineStartResponse, err error) {
			return &fly.MachineStartResponse{}, nil
		},
		GetFunc: func(ctx context.Context, appName, machineID string) (*fly.Machine, error) {
			for _, m := range newMachines {
				if m.ID == machineID {
					return m, nil
				}
			}
			// Return the created machine for the newly launched machine
			return &fly.Machine{
				ID:         machineID,
				State:      "started",
				HostStatus: fly.HostStatusOk,
				Config:     &fly.MachineConfig{Image: "image2"},
			}, nil
		},
		GetProcessesFunc: func(ctx context.Context, appName, machineID string) (fly.MachinePsResponse, error) {
			return fly.MachinePsResponse{}, nil
		},
		RefreshLeaseFunc: func(ctx context.Context, appName, machineID string, ttl *int, nonce string) (*fly.MachineLease, error) {
			return &fly.MachineLease{
				Status: "success",
				Data: &fly.MachineLeaseData{
					Nonce: nonce,
				},
			}, nil
		},
	}

	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
	md := &machineDeployment{
		flapsClient: flapsClient,
		io:          iostreams.FromContext(ctx),
		app: &flaps.App{
			Name: "myapp",
		},
		appConfig:       &appconfig.Config{AppName: "myapp"},
		waitTimeout:     10 * time.Second,
		deployRetries:   5,
		maxUnavailable:  3,
		skipSmokeChecks: true,
	}

	oldAppState := &AppState{
		Machines: oldMachines,
	}
	newAppState := &AppState{
		Machines: newMachines,
	}

	// skipSmokeChecks=false ensures we enter the code path that previously
	// dereferenced oldMachine.ID (which is nil for new machines).
	settings := updateMachineSettings{
		pushForward:      true,
		skipHealthChecks: false,
		skipSmokeChecks:  false,
	}

	err := md.updateMachinesWRecovery(ctx, oldAppState, oldAppState, newAppState, nil, settings)
	assert.NoError(t, err)
}

func TestUpdateConfirmsOmittedLeaseTarget(t *testing.T) {
	for _, tc := range []struct {
		name, wantErr         string
		leases, reads, writes int
	}{
		{"stopped", "", 1, 1, 1},
		{"changed version", "could not confirm omitted Machine", 1, 1, 0},
		{"planned replacement", "could not confirm omitted Machine", 1, 1, 0},
		{"missing nonce", "missing lease nonce", 0, 0, 0},
		{"canceled read", "context canceled", 1, 1, 0},
		{"already applied", "", 1, 2, 1},
		{"lease miss then listed", "", 1, 0, 1},
		{"lease miss then found by ID", "", 1, 1, 1},
		{"lease miss then forbidden", "forbidden", 0, 1, 0},
		{"lease miss then changed version", "could not confirm", 0, 1, 0},
		{"lease miss then listed then omitted", "failed to acquire leases", 1, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(withQuietIOStreams(t.Context()))
			defer cancel()
			id := t.Name()
			t.Cleanup(func() { healthChecksPassed.Delete(id) })
			planned := &fly.Machine{ID: id, Version: "v1", HostStatus: fly.HostStatusOk, State: "stopped", LeaseNonce: "from-plan",
				Config: &fly.MachineConfig{Image: "new", Metadata: map[string]string{
					"fly_platform_version": "v2", "fly_process_group": "app", deployUpdateIDMetadataKey: "update",
				}}}
			live := *planned
			live.Config = &fly.MachineConfig{Image: "old", Metadata: map[string]string{"fly_platform_version": "v2"}}
			live.LeaseNonce = "from-read"
			switch tc.name {
			case "changed version", "lease miss then changed version":
				live.Version = "v2"
			case "planned replacement":
				planned.State = "replacing"
			}
			var acquired, released, reads, writes, lists int
			client := &mock.FlapsClient{
				AcquireLeaseFunc: func(_ context.Context, _, target string, _ *int) (*fly.MachineLease, error) {
					assert.Equal(t, id, target)
					if tc.name == "missing nonce" {
						return &fly.MachineLease{}, nil
					}
					if strings.HasPrefix(tc.name, "lease miss") && lists == 0 {
						return nil, &flaps.FlapsError{ResponseStatusCode: 404, OriginalError: errors.New("machine missing")}
					}
					acquired++

					return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: "owned"}}, nil
				},
				ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
					lists++
					if strings.HasPrefix(tc.name, "lease miss then listed") && lists == 1 {
						return []*fly.Machine{&live}, nil
					}

					return nil, nil
				},
				GetFunc: func(_ context.Context, app, target string) (*fly.Machine, error) {
					if strings.HasPrefix(tc.name, "lease miss") {
						assert.Equal(t, 0, acquired)
					} else {
						assert.Equal(t, 1, acquired-released)
					}
					assert.Equal(t, "myapp", app)
					assert.Equal(t, id, target)
					reads++
					if tc.name == "lease miss then forbidden" {
						return nil, &flaps.FlapsError{ResponseStatusCode: 403, OriginalError: errors.New("forbidden")}
					}
					if tc.name == "canceled read" {
						cancel()
						return nil, context.Canceled
					}

					return &live, nil
				},
				UpdateFunc: func(_ context.Context, _ string, input fly.LaunchMachineInput, nonce string) (*fly.Machine, error) {
					assert.Equal(t, "owned", nonce)
					assert.Equal(t, id, input.ID)
					assert.True(t, input.SkipLaunch)
					writes++
					switch tc.name {
					case "already applied":
						live.Config, live.Version = input.Config, "v2"
						return nil, errors.New("lost response")
					case "lease miss then listed then omitted":
						return nil, errors.New("update failed")
					}

					return planned, nil
				},
				LaunchFunc: func(context.Context, string, fly.LaunchMachineInput) (*fly.Machine, error) {
					t.Error("attempted to create a duplicate Machine")
					return nil, assert.AnError
				},
				ReleaseLeaseFunc: func(ctx context.Context, _, target, nonce string) error {
					assert.NoError(t, ctx.Err())
					assert.Equal(t, id, target)
					assert.Equal(t, "owned", nonce)
					released++

					return nil
				},
				WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error { return nil },
			}
			ctx = flapsutil.NewContextWithClient(ctx, client)
			md := &machineDeployment{flapsClient: client, io: iostreams.FromContext(ctx), app: &flaps.App{Name: "myapp"},
				appConfig: &appconfig.Config{AppName: "myapp"}, strategy: "immediate", maxUnavailable: 1,
				deployRetries: 1, deployRetryBackoff: func(int) time.Duration { return 0 },
				waitTimeout: time.Second, leaseTimeout: time.Minute, leaseDelayBetween: time.Hour}
			state := &AppState{}
			err := md.updateMachinesWRecovery(ctx, state, state, &AppState{Machines: []*fly.Machine{planned}}, nil,
				updateMachineSettings{pushForward: true, skipSmokeChecks: true, skipHealthChecks: true})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.writes, writes)
			assert.Equal(t, tc.reads, reads)
			assert.Equal(t, tc.leases, acquired)
			assert.Equal(t, acquired, released)
			assert.Empty(t, planned.LeaseNonce)
		})
	}
}

func TestUpdateMachinesRecoversWhenLeaseTargetWasDeleted(t *testing.T) {
	t.Parallel()
	for _, strategy := range []string{"rolling", "canary"} {
		t.Run(strategy, func(t *testing.T) {
			testDeletedLeaseTarget(t, strategy, false)
		})
	}
	t.Run("omitted survivor", func(t *testing.T) {
		testDeletedLeaseTarget(t, "rolling", true)
	})
}

func testDeletedLeaseTarget(t *testing.T, strategy string, omitted bool) {
	t.Helper()
	t.Cleanup(func() { healthChecksPassed.Delete("lease-target-1"); healthChecksPassed.Delete("lease-target-2") })

	ctx := withQuietIOStreams(context.Background())
	oldMachines := []*fly.Machine{
		{ID: "lease-target-1", State: "started", Region: "iad", HostStatus: fly.HostStatusOk, Config: &fly.MachineConfig{Image: "image1"}},
		{ID: "lease-target-2", State: "started", Region: "iad", HostStatus: fly.HostStatusOk, Config: &fly.MachineConfig{Image: "image1"}},
	}
	desiredMachines := lo.Map(oldMachines, func(m *fly.Machine, _ int) *fly.Machine {
		return &fly.Machine{ID: m.ID, State: m.State, Region: m.Region, HostStatus: m.HostStatus, Config: &fly.MachineConfig{Image: "image2"}}
	})
	// Only the second Machine is gone, even when both lists omit the survivor.
	oldMachines[0].Version, desiredMachines[0].Version = "v1", "v1"
	oldMachines[0].Config.Metadata = map[string]string{"fly_platform_version": "v2"}
	var updates, releases, missingReads atomic.Int32
	firstLeaseAcquired := make(chan struct{})
	var launchCalls atomic.Int32
	var leaseCalls sync.Map

	flapsClient := &mock.FlapsClient{
		AcquireLeaseFunc: func(_ context.Context, _ string, machineID string, _ *int) (*fly.MachineLease, error) {
			calls, _ := leaseCalls.LoadOrStore(machineID, new(atomic.Int32))
			calls.(*atomic.Int32).Add(1)
			switch machineID {
			case "lease-target-1":
				select {
				case <-firstLeaseAcquired:
				default:
					close(firstLeaseAcquired)
				}
			case "lease-target-2":
				<-firstLeaseAcquired

				return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusNotFound, OriginalError: errors.New("failed to get lease on VM lease-target-2: machine not found")}
			}

			return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: machineID + "nonce"}}, nil
		},
		ReleaseLeaseFunc: func(_ context.Context, _, id, nonce string) error {
			assert.Equal(t, id+"nonce", nonce)
			if id == "lease-target-1" {
				releases.Add(1)
			}

			return nil
		},
		ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
			if omitted {
				return nil, nil
			}

			return oldMachines[:1], nil
		},
		GetFunc: func(_ context.Context, _, id string) (*fly.Machine, error) {
			if id == "lease-target-2" {
				missingReads.Add(1)
				if omitted {
					return &fly.Machine{ID: id, State: fly.MachineStateDestroyed}, nil
				}

				return nil, flaps.ErrFlapsNotFound
			}
			assert.Equal(t, "lease-target-1", id)
			if updates.Load() > 0 {
				return &fly.Machine{ID: id, State: "started", Version: "v2", Config: desiredMachines[0].Config}, nil
			}
			assert.True(t, omitted)

			return oldMachines[0], nil
		},
		UpdateFunc: func(_ context.Context, _ string, input fly.LaunchMachineInput, nonce string) (*fly.Machine, error) {
			assert.Equal(t, "lease-target-1", input.ID)
			assert.Equal(t, input.ID+"nonce", nonce)
			updates.Add(1)

			return &fly.Machine{ID: input.ID, Version: "v2", State: "started", Region: "iad", HostStatus: fly.HostStatusOk, Config: input.Config}, nil
		},
		LaunchFunc: func(_ context.Context, _ string, input fly.LaunchMachineInput) (*fly.Machine, error) {
			launchCalls.Add(1)

			return &fly.Machine{ID: "replacement2", State: "started", Region: "iad", HostStatus: fly.HostStatusOk, Config: input.Config}, nil
		},
		WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error { return nil },
		GetProcessesFunc: func(context.Context, string, string) (fly.MachinePsResponse, error) {
			return fly.MachinePsResponse{}, nil
		},
		RefreshLeaseFunc: func(_ context.Context, _ string, _ string, _ *int, nonce string) (*fly.MachineLease, error) {
			return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: nonce}}, nil
		},
	}
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
	md := &machineDeployment{
		flapsClient:       flapsClient,
		io:                iostreams.FromContext(ctx),
		app:               &flaps.App{Name: "myapp"},
		appConfig:         &appconfig.Config{AppName: "myapp"},
		waitTimeout:       time.Second,
		leaseTimeout:      time.Minute,
		leaseDelayBetween: time.Hour,
		strategy:          strategy,
		maxUnavailable:    2,
	}

	state := &AppState{Machines: oldMachines}
	if omitted {
		state.Machines = oldMachines[1:]
	}
	err := md.updateMachinesWRecovery(ctx, state, state,
		&AppState{Machines: desiredMachines},
		nil,
		updateMachineSettings{pushForward: true, skipHealthChecks: true, skipSmokeChecks: true},
	)
	require.NoError(t, err)
	if strategy == "rolling" {
		require.EqualValues(t, 1, missingReads.Load())
	} else {
		require.Zero(t, missingReads.Load())
	}
	require.EqualValues(t, 1, updates.Load())
	require.EqualValues(t, 1, releases.Load())
	require.EqualValues(t, 1, launchCalls.Load())
	machine1Calls, ok := leaseCalls.Load("lease-target-1")
	require.True(t, ok)
	require.EqualValues(t, 1, machine1Calls.(*atomic.Int32).Load(), "recovery should retain the surviving Machine's lease")
	machine2Calls, ok := leaseCalls.Load("lease-target-2")
	require.True(t, ok)
	require.EqualValues(t, 1, machine2Calls.(*atomic.Int32).Load(), "a missing Machine should trigger a replan instead of repeated lease requests")
	replacementCalls, ok := leaseCalls.Load("replacement2")
	require.True(t, ok)
	require.EqualValues(t, 1, replacementCalls.(*atomic.Int32).Load())
}

func TestUpdateMachinesReacquiresLeaseWhenNotFoundTargetStillExists(t *testing.T) {
	t.Parallel()
	t.Cleanup(func() { healthChecksPassed.Delete("lease-retry-1") })

	ctx := withQuietIOStreams(context.Background())
	oldMachine := &fly.Machine{ID: "lease-retry-1", State: "started", Region: "iad", HostStatus: fly.HostStatusOk, Config: &fly.MachineConfig{Image: "image1"}}
	desiredMachine := &fly.Machine{ID: oldMachine.ID, State: oldMachine.State, Region: oldMachine.Region, HostStatus: oldMachine.HostStatus, Config: &fly.MachineConfig{Image: "image2"}}
	var leaseCalls atomic.Int32
	var updateCalls atomic.Int32

	flapsClient := &mock.FlapsClient{
		AcquireLeaseFunc: func(_ context.Context, _ string, machineID string, _ *int) (*fly.MachineLease, error) {
			if leaseCalls.Add(1) == 1 {
				return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusNotFound, OriginalError: errors.New("failed to get lease on VM lease-retry-1: machine not found")}
			}

			return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: machineID + "nonce"}}, nil
		},
		ReleaseLeaseFunc: func(context.Context, string, string, string) error { return nil },
		ListFunc:         func(context.Context, string, string) ([]*fly.Machine, error) { return []*fly.Machine{oldMachine}, nil },
		UpdateFunc: func(_ context.Context, _ string, input fly.LaunchMachineInput, nonce string) (*fly.Machine, error) {
			if nonce == "" {
				return nil, errors.New("update attempted without a lease")
			}
			updateCalls.Add(1)

			return &fly.Machine{ID: input.ID, State: "started", Region: "iad", HostStatus: fly.HostStatusOk, Config: input.Config}, nil
		},
		WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error { return nil },
		GetProcessesFunc: func(context.Context, string, string) (fly.MachinePsResponse, error) {
			return fly.MachinePsResponse{}, nil
		},
		RefreshLeaseFunc: func(_ context.Context, _ string, _ string, _ *int, nonce string) (*fly.MachineLease, error) {
			return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: nonce}}, nil
		},
	}
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
	md := &machineDeployment{
		flapsClient:       flapsClient,
		io:                iostreams.FromContext(ctx),
		app:               &flaps.App{Name: "myapp"},
		appConfig:         &appconfig.Config{AppName: "myapp"},
		waitTimeout:       time.Second,
		leaseTimeout:      time.Minute,
		leaseDelayBetween: time.Hour,
		maxUnavailable:    1,
	}

	err := md.updateMachinesWRecovery(ctx,
		&AppState{Machines: []*fly.Machine{oldMachine}},
		&AppState{Machines: []*fly.Machine{oldMachine}},
		&AppState{Machines: []*fly.Machine{desiredMachine}},
		nil,
		updateMachineSettings{pushForward: true, skipHealthChecks: true, skipSmokeChecks: true},
	)
	require.NoError(t, err)
	require.EqualValues(t, 2, leaseCalls.Load())
	require.EqualValues(t, 1, updateCalls.Load())
}

func TestAcquireLeasesDoesNotRecoverPastAnotherLeaseFailure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		otherErr error
		contains string
	}{
		{name: "conflict", otherErr: &flaps.FlapsError{ResponseStatusCode: http.StatusConflict, OriginalError: errors.New("lease currently held by another deploy")}, contains: "lease currently held"},
		{name: "cancellation", otherErr: context.Canceled, contains: context.Canceled.Error()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx := withQuietIOStreams(context.Background())
			machines := []*fly.Machine{
				{ID: "missing", HostStatus: fly.HostStatusOk},
				{ID: "other", HostStatus: fly.HostStatusOk},
			}
			flapsClient := &mock.FlapsClient{
				AcquireLeaseFunc: func(_ context.Context, _ string, machineID string, _ *int) (*fly.MachineLease, error) {
					if machineID == "missing" {
						return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusNotFound, OriginalError: errors.New("machine not found")}
					}

					return nil, tt.otherErr
				},
			}
			md := &machineDeployment{
				flapsClient:  flapsClient,
				io:           iostreams.FromContext(ctx),
				app:          &flaps.App{Name: "myapp"},
				leaseTimeout: time.Minute,
			}
			pairs := []machinePairing{{oldMachine: machines[0]}, {oldMachine: machines[1]}}
			status := statuslogger.Create(ctx, len(pairs), false)
			logger := NewMachineLogger(map[string]statuslogger.StatusLine{}, status)
			logger.initFromMachinePairs(pairs)

			for _, first := range []int{-1, 0} {
				err := md.acquireLeases(ctx, pairs, len(pairs), logger, first)
				require.ErrorContains(t, err, tt.contains)
				var missingErr *missingLeaseTargetError
				require.False(t, errors.As(err, &missingErr))
			}
		})
	}
}

func TestClearMachineLeaseBoundsEachAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		client := &mock.FlapsClient{
			ReleaseLeaseFunc: func(ctx context.Context, _, _, nonce string) error {
				calls++
				require.Equal(t, "held", nonce)
				deadline, ok := ctx.Deadline()
				require.True(t, ok, "release attempt %d has no deadline", calls)
				require.Equal(t, 10*time.Second, time.Until(deadline))
				if calls == 3 {
					return nil
				}
				// Stall both the owner's release and the first direct retry.
				<-ctx.Done()

				return ctx.Err()
			},
		}
		ios, _, _, _ := iostreams.Test()
		md := &machineDeployment{flapsClient: client, app: &flaps.App{Name: "app"}}
		m := &fly.Machine{ID: "m1", LeaseNonce: "held"}
		owner := machine.NewLeasableMachine(client, ios, md.app.Name, m, false)

		require.NoError(t, md.clearMachineLease(context.WithoutCancel(t.Context()), m.ID, m.LeaseNonce, owner))
		require.Equal(t, 3, calls)
		require.False(t, owner.HasLease())
	})
}

func TestClearMachineLeaseAcceptsMissingLease(t *testing.T) {
	notFound := &flaps.FlapsError{ResponseStatusCode: http.StatusNotFound, OriginalError: errors.New("lease not found")}
	unauthorized := &flaps.FlapsError{ResponseStatusCode: http.StatusUnauthorized, OriginalError: errors.New("unauthorized")}

	tests := []struct {
		name    string
		replies []error // The last one repeats.
		calls   int
		wantErr error
	}{
		{name: "already gone", replies: []error{notFound}, calls: 2},
		{name: "gone after a lost reply", replies: []error{context.DeadlineExceeded, notFound}, calls: 3},
		{name: "released after a wrong 404", replies: []error{notFound, nil}, calls: 2},
		{name: "other failures still use every attempt", replies: []error{unauthorized}, calls: 6, wantErr: unauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				client := &mock.FlapsClient{
					ReleaseLeaseFunc: func(context.Context, string, string, string) error {
						reply := tt.replies[min(calls, len(tt.replies)-1)]
						calls++

						return reply
					},
				}
				ios, _, _, _ := iostreams.Test()
				md := &machineDeployment{flapsClient: client, app: &flaps.App{Name: "app"}}
				m := &fly.Machine{ID: "m1", LeaseNonce: "held"}
				owner := machine.NewLeasableMachine(client, ios, md.app.Name, m, false)

				require.ErrorIs(t, md.clearMachineLease(t.Context(), m.ID, m.LeaseNonce, owner), tt.wantErr)
				require.Equal(t, tt.calls, calls)
			})
		})
	}
}

func TestVerifyRollingLeasesKeepsFractionalTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requested := 2900 * time.Millisecond
		m := &fly.Machine{ID: "m1", Version: "v1", LeaseNonce: "held", HostStatus: fly.HostStatusOk}
		client := &mock.FlapsClient{
			FindLeaseFunc: func(ctx context.Context, _, _ string) (*fly.MachineLease, error) {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(2500 * time.Millisecond):
					return &fly.MachineLease{Data: &fly.MachineLeaseData{Version: m.Version, Nonce: m.LeaseNonce}}, nil
				}
			},
		}
		md := &machineDeployment{flapsClient: client, app: &flaps.App{Name: "app"}, leaseTimeout: deploymentLeaseDuration(&requested)}
		pairs := []machinePairing{{plannedID: m.ID, oldMachine: m, newMachine: m}}
		require.NoError(t, md.verifyRollingLeases(t.Context(), pairs, 1))
	})
}

func TestVerifyRollingLeasesDuringStagedReplacement(t *testing.T) {
	original := &fly.Machine{ID: "original", LeaseNonce: "held"}
	sibling := &fly.Machine{ID: "sibling", LeaseNonce: "held"}
	pairs := []machinePairing{
		{plannedID: original.ID, oldMachine: original, newMachine: original},
		{plannedID: sibling.ID, oldMachine: sibling, newMachine: sibling},
	}
	current := &fly.Machine{ID: original.ID, State: fly.MachineStateStarted}
	siblingNonce := "held"
	client := &mock.FlapsClient{
		FindLeaseFunc: func(_ context.Context, _, id string) (*fly.MachineLease, error) {
			if id == original.ID {
				return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusNotFound, OriginalError: errors.New("not found")}
			}
			return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: siblingNonce}}, nil
		},
		GetFunc: func(_ context.Context, _, id string) (*fly.Machine, error) {
			assert.Equal(t, original.ID, id)
			return current, nil
		},
	}
	md := &machineDeployment{flapsClient: client, app: &flaps.App{Name: "myapp"}, leaseTimeout: time.Second}
	md.stagedReplacements.Store(original.ID, &stagedReplacement{ready: true})
	require.ErrorContains(t, md.verifyRollingLeases(t.Context(), pairs, 1), "checking lease")
	current.State = fly.MachineStateDestroyed
	require.NoError(t, md.verifyRollingLeases(t.Context(), pairs, 1))
	siblingNonce = "other"
	require.ErrorContains(t, md.verifyRollingLeases(t.Context(), pairs, 1), "lost lease")
}

func TestRollingLeaseCheckPrefersLostOwnershipOverThrottling(t *testing.T) {
	a := &fly.Machine{ID: "a", LeaseNonce: "held"}
	b := &fly.Machine{ID: "b", LeaseNonce: "held"}
	client := &mock.FlapsClient{
		FindLeaseFunc: func(_ context.Context, _, id string) (*fly.MachineLease, error) {
			if id == a.ID {
				return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusTooManyRequests, OriginalError: errors.New("rate limited")}
			}
			return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: "other"}}, nil
		},
	}
	md := &machineDeployment{flapsClient: client, app: &flaps.App{Name: "myapp"}, leaseTimeout: time.Second}
	err := md.verifyRollingLeases(t.Context(), []machinePairing{
		{plannedID: a.ID, oldMachine: a, newMachine: a},
		{plannedID: b.ID, oldMachine: b, newMachine: b},
	}, 1)
	var terminal *unrecoverableError
	require.ErrorAs(t, err, &terminal)
	require.ErrorContains(t, err, "lost lease")
}

func TestRollingLeaseOrder(t *testing.T) {
	t.Parallel()
	const a, b = "rolling-a", "rolling-b"
	for _, tt := range []struct {
		name    string
		want    []string
		wantErr string
	}{
		{"unchanged", []string{a, b}, ""},
		{"unreachable first", []string{a, b}, "replacement denied"},
		{"stale plan", []string{a}, "changed"},
		{"changed first", []string{a}, "changed"},
		{"changed first with failed release", []string{a}, "changed"},
		{"missing grant version", []string{a}, "missing lease version"},
		{"missing lookup version", []string{a, b}, "missing lease version"},
		{"changed second", []string{a, b}, "changed"},
		{"changed before grant", []string{a, b}, "changed"},
		{"lost lease", []string{a, b}, "lost lease"},
		{"lease lookup 404", []string{a, b}, "checking lease"},
		{"stalled lookup", []string{a, b}, "deadline exceeded"},
		{"changed after 404", []string{b, a}, "changed"},
		{"unchanged after 404", []string{b, a}, ""},
		{"empty grant", nil, "missing lease nonce"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := withQuietIOStreams(t.Context())
			retryMissing := tt.name == "changed after 404" || tt.name == "unchanged after 404"
			var old, plan AppState
			if tt.name == "unreachable first" {
				const id = "rolling-0"
				t.Cleanup(func() { healthChecksPassed.Delete(id) })
				m := &fly.Machine{ID: id, State: "started", Region: "iad", HostStatus: fly.HostStatusUnreachable, IncompleteConfig: &fly.MachineConfig{Image: "old"}}
				old.Machines = append(old.Machines, m)
				plan.Machines = append(plan.Machines, &fly.Machine{ID: id, State: "replacing", Config: &fly.MachineConfig{Image: "new"}})
			}
			for _, id := range []string{b, a} {
				t.Cleanup(func() { healthChecksPassed.Delete(id) })
				m := &fly.Machine{ID: id, State: "started", Region: "iad", HostStatus: fly.HostStatusOk, Version: "old", Config: &fly.MachineConfig{Image: "old"}}
				desired := *m
				desired.Config = &fly.MachineConfig{Image: "new"}
				if tt.name == "stale plan" {
					desired.Version = "earlier"
				}
				old.Machines = append(old.Machines, m)
				plan.Machines = append(plan.Machines, &desired)
			}
			var mu sync.Mutex
			var acquired, verified, released, writes []string
			missing := &flaps.FlapsError{ResponseStatusCode: http.StatusNotFound, OriginalError: errors.New("not found")}
			client := &mock.FlapsClient{
				AcquireLeaseFunc: func(_ context.Context, _ string, id string, _ *int) (*fly.MachineLease, error) {
					if tt.name == "empty grant" {
						return &fly.MachineLease{}, nil
					}
					if retryMissing && id == a && len(acquired) == 0 {
						return nil, missing
					}
					acquired = append(acquired, id)
					version := "old"
					if (tt.name == "changed first" || tt.name == "changed first with failed release") && id == a || tt.name == "changed second" && id == b {
						version = "new"
					}
					if tt.name == "missing grant version" {
						version = ""
					}

					return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: id, Version: version}}, nil
				},
				FindLeaseFunc: func(ctx context.Context, _ string, id string) (*fly.MachineLease, error) {
					verified = append(verified, id)
					data := &fly.MachineLeaseData{Nonce: id, Version: "old"}
					switch tt.name {
					case "stalled lookup":
						if _, ok := ctx.Deadline(); !ok {
							return nil, errors.New("unbounded lease check")
						}
						<-ctx.Done()

						return nil, ctx.Err()
					case "lost lease":
						data.Nonce = "other"
					case "missing lookup version":
						data.Version = ""
					case "lease lookup 404":
						return nil, missing
					case "changed before grant", "changed after 404":
						if id == a {
							data.Version = "new"
						}
					}

					return &fly.MachineLease{Data: data}, nil
				},
				ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
					require.True(t, retryMissing)

					return old.Machines, nil
				},
				ReleaseLeaseFunc: func(_ context.Context, _ string, id, nonce string) error {
					mu.Lock()
					defer mu.Unlock()
					assert.Equal(t, id, nonce)
					released = append(released, id)
					if tt.name == "changed first with failed release" {
						return errors.New("release failed")
					}

					return nil
				},
				LaunchFunc: func(context.Context, string, fly.LaunchMachineInput) (*fly.Machine, error) {
					return nil, &unrecoverableError{err: errors.New("replacement denied")}
				},
				UpdateFunc: func(_ context.Context, _ string, input fly.LaunchMachineInput, nonce string) (*fly.Machine, error) {
					assert.Equal(t, input.ID, nonce)
					writes = append(writes, input.ID)

					return &fly.Machine{ID: input.ID, State: "started", Version: "old", Config: input.Config}, nil
				},
				GetProcessesFunc: func(context.Context, string, string) (fly.MachinePsResponse, error) {
					return fly.MachinePsResponse{}, nil
				},
			}
			ctx = flapsutil.NewContextWithClient(ctx, client)
			md := &machineDeployment{
				strategy: "rolling", maxUnavailable: 1,
				flapsClient: client, io: iostreams.FromContext(ctx),
				app: &flaps.App{Name: "myapp"}, appConfig: &appconfig.Config{AppName: "myapp"},
				leaseTimeout: time.Second, leaseDelayBetween: time.Hour,
			}
			err := md.updateMachinesWRecovery(ctx, &old, &old, &plan, nil, updateMachineSettings{
				pushForward: true, skipHealthChecks: true, skipSmokeChecks: true,
			})
			if tt.wantErr == "" {
				require.NoError(t, err)
				require.Equal(t, []string{b, a}, writes)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
				require.Equal(t, tt.name == "changed first", flyerr.IsExpected(err))
				require.Empty(t, writes)
			}
			if tt.name == "unreachable first" {
				require.ElementsMatch(t, []string{a, b}, verified)
			}
			require.Equal(t, tt.want, acquired)
			if tt.name == "changed first with failed release" {
				require.Equal(t, []string{a, a, a, a, a, a}, released)

				return
			}
			require.ElementsMatch(t, acquired, released)
		})
	}
}

func TestIsMissingLeaseTarget(t *testing.T) {
	t.Parallel()

	notFound := &flaps.FlapsError{ResponseStatusCode: http.StatusNotFound, OriginalError: errors.New("machine not found")}
	require.True(t, isMissingLeaseTarget(notFound))
	require.True(t, isMissingLeaseTarget(fmt.Errorf("acquire lease: %w", notFound)))
	require.False(t, isMissingLeaseTarget(&flaps.FlapsError{ResponseStatusCode: http.StatusConflict, OriginalError: errors.New("machine not found")}))
	require.False(t, isMissingLeaseTarget(errors.New("404 machine not found")))
}

// TestUpdateProcessGroupScaleUpErrorDoesNotPanic verifies that when
// updateMachineWChecks returns an error for a scale-up pairing
// (oldMachine=nil), updateProcessGroup formats the error without
// dereferencing oldMachine. Before the fix, this panicked inside an
// errgroup goroutine and crashed the process.
func TestUpdateProcessGroupScaleUpErrorDoesNotPanic(t *testing.T) {
	t.Parallel()

	ctx := withQuietIOStreams(context.Background())

	// Empty old state and a single new machine produces exactly one pairing
	// {oldMachine: nil, newMachine: ...}, hitting the scale-up code path.
	oldMachines := []*fly.Machine{}
	newMachines := []*fly.Machine{
		{
			ID:         "new-machine",
			State:      "started",
			Region:     "iad",
			HostStatus: fly.HostStatusOk,
			Config: &fly.MachineConfig{
				Image: "image1",
			},
		},
	}

	flapsClient := &mock.FlapsClient{
		AcquireLeaseFunc: func(ctx context.Context, appName, machineID string, ttl *int) (*fly.MachineLease, error) {
			return &fly.MachineLease{
				Data: &fly.MachineLeaseData{
					Nonce: machineID + "nonce",
				},
			}, nil
		},
		ReleaseLeaseFunc: func(ctx context.Context, appName, machineID, nonce string) error {
			return nil
		},
		RefreshLeaseFunc: func(ctx context.Context, appName, machineID string, ttl *int, nonce string) (*fly.MachineLease, error) {
			return &fly.MachineLease{
				Status: "success",
				Data:   &fly.MachineLeaseData{Nonce: nonce},
			}, nil
		},
		// LaunchFunc fails so updateOrCreateMachine's scale-up arm returns an
		// error, which propagates back through updateMachineWChecks to the
		// error-formatting branch in updateProcessGroup.
		LaunchFunc: func(ctx context.Context, appName string, builder fly.LaunchMachineInput) (out *fly.Machine, err error) {
			return nil, assert.AnError
		},
		ListFunc: func(ctx context.Context, appName, state string) ([]*fly.Machine, error) {
			return oldMachines, nil
		},
		GetFunc: func(ctx context.Context, appName, machineID string) (*fly.Machine, error) {
			return &fly.Machine{
				ID:         machineID,
				State:      "started",
				HostStatus: fly.HostStatusOk,
				Config:     &fly.MachineConfig{Image: "image1"},
			}, nil
		},
	}

	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
	md := &machineDeployment{
		flapsClient: flapsClient,
		io:          iostreams.FromContext(ctx),
		app: &flaps.App{
			Name: "myapp",
		},
		appConfig:       &appconfig.Config{AppName: "myapp"},
		waitTimeout:     10 * time.Second,
		deployRetries:   0,
		maxUnavailable:  3,
		skipSmokeChecks: false,
	}

	oldAppState := &AppState{Machines: oldMachines}
	newAppState := &AppState{Machines: newMachines}

	// pushForward=false makes the error propagate immediately instead of
	// retrying, so we can assert on it.
	settings := updateMachineSettings{
		pushForward:      false,
		skipHealthChecks: false,
		skipSmokeChecks:  false,
	}

	err := md.updateMachinesWRecovery(ctx, oldAppState, oldAppState, newAppState, nil, settings)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "new-machine",
		"error must reference the new machine's ID; if oldMachine.ID was used, the test would have panicked instead")
}

func TestUpdateOrCreateMachine(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ctx = withQuietIOStreams(ctx)

	destroyedMachine := false
	updatedMachine := false
	createMachine := false

	reset := func() {
		destroyedMachine = false
		updatedMachine = false
		createMachine = false
	}

	flapsClient := &mock.FlapsClient{
		AcquireLeaseFunc: func(ctx context.Context, appName, machineID string, ttl *int) (*fly.MachineLease, error) {
			return &fly.MachineLease{
				Data: &fly.MachineLeaseData{
					Nonce: "nonce",
				},
			}, nil
		},
		DestroyFunc: func(ctx context.Context, appName string, input fly.RemoveMachineInput, nonce string) (err error) {
			destroyedMachine = true

			return nil
		},
		UpdateFunc: func(ctx context.Context, appName string, builder fly.LaunchMachineInput, nonce string) (out *fly.Machine, err error) {
			updatedMachine = true

			return &fly.Machine{
				ID:         builder.ID,
				Config:     builder.Config,
				State:      "started",
				HostStatus: fly.HostStatusOk,
				LeaseNonce: "nonce",
			}, nil
		},
		LaunchFunc: func(ctx context.Context, appName string, builder fly.LaunchMachineInput) (out *fly.Machine, err error) {
			createMachine = true

			return &fly.Machine{
				ID:         builder.ID,
				Config:     builder.Config,
				State:      "started",
				HostStatus: fly.HostStatusOk,
				LeaseNonce: "nonce",
			}, nil
		},
	}

	oldMachine := &fly.Machine{
		ID:         "machine1",
		HostStatus: fly.HostStatusOk,
		Config: &fly.MachineConfig{
			Image: "image1",
		},
		LeaseNonce: "nonce",
	}
	newMachine := &fly.Machine{
		ID:         "machine1",
		HostStatus: fly.HostStatusOk,
		Config: &fly.MachineConfig{
			Image: "image2",
		},
		LeaseNonce: "nonce",
	}

	md := &machineDeployment{
		flapsClient: flapsClient,
		io:          iostreams.FromContext(ctx),
		app: &flaps.App{
			Name: "myapp",
		},
		appConfig: &appconfig.Config{AppName: "myapp"},
	}

	statuslogger := statuslogger.Create(ctx, 1, false)
	sl := statuslogger.Line(0)

	// destroy old machine
	reset()
	mach, lease, err := md.updateOrCreateMachine(ctx, oldMachine, nil, false, sl)
	assert.NoError(t, err)
	assert.True(t, destroyedMachine)
	assert.Nil(t, mach)
	assert.Nil(t, lease)

	// update old machine
	reset()
	mach, lease, err = md.updateOrCreateMachine(ctx, oldMachine, newMachine, false, sl)
	assert.NoError(t, err)
	assert.True(t, updatedMachine)
	assert.NotNil(t, mach)
	assert.Nil(t, lease)
	assert.Equal(t, mach.Config, newMachine.Config)

	// create new machine
	reset()
	mach, lease, err = md.updateOrCreateMachine(ctx, nil, newMachine, false, sl)
	assert.NoError(t, err)
	assert.True(t, createMachine)
	assert.NotNil(t, mach)
	assert.NotNil(t, lease)
	assert.Equal(t, mach.Config, newMachine.Config)

	// new and old machines are nil, so noop
	reset()
	mach, lease, err = md.updateOrCreateMachine(ctx, nil, nil, false, sl)
	assert.NoError(t, err)
	assert.False(t, destroyedMachine)
	assert.False(t, updatedMachine)
	assert.False(t, createMachine)
	assert.Nil(t, mach)
	assert.Nil(t, lease)

}

func TestRetryBackoff(t *testing.T) {
	t.Parallel()

	// 1-based, exponential, capped at 15s (and no overflow for large attempts).
	assert.Equal(t, 1*time.Second, retryBackoff(1))
	assert.Equal(t, 2*time.Second, retryBackoff(2))
	assert.Equal(t, 4*time.Second, retryBackoff(3))
	assert.Equal(t, 8*time.Second, retryBackoff(4))
	assert.Equal(t, 15*time.Second, retryBackoff(5))
	assert.Equal(t, 15*time.Second, retryBackoff(6))
	assert.Equal(t, 15*time.Second, retryBackoff(1000))

	// Defensive clamp for non-positive attempts.
	assert.Equal(t, 1*time.Second, retryBackoff(0))
	assert.Equal(t, 1*time.Second, retryBackoff(-5))
}

// TestWaitForReplacingMachinesToSettle checks that on a recovery retry we wait for
// machines that are mid-replace to settle before re-issuing updates, and that we
// don't waste a wait on machines that are already in a stable state.
func TestWaitForReplacingMachinesToSettle(t *testing.T) {
	t.Parallel()

	ctx := withQuietIOStreams(context.Background())

	var mu sync.Mutex
	waited := map[string]bool{}
	flapsClient := &mock.FlapsClient{
		WaitFunc: func(ctx context.Context, appName, machineID string, waitOpts ...flaps.WaitOption) error {
			mu.Lock()
			waited[machineID] = true
			mu.Unlock()

			return nil
		},
	}

	md := &machineDeployment{
		flapsClient: flapsClient,
		io:          iostreams.FromContext(ctx),
		app:         &flaps.App{Name: "myapp"},
		waitTimeout: 30 * time.Second,
	}

	state := &AppState{Machines: []*fly.Machine{
		{ID: "replacing1", State: "replacing"},
		{ID: "started1", State: "started"},
		{ID: "stopped1", State: "stopped"},
	}}

	slLogger := statuslogger.Create(ctx, len(state.Machines), false)
	machineLogger := NewMachineLogger(map[string]statuslogger.StatusLine{}, slLogger)
	machineLogger.initFromMachinePairs([]machinePairing{
		{oldMachine: state.Machines[0]},
		{oldMachine: state.Machines[1]},
		{oldMachine: state.Machines[2]},
	})

	md.waitForReplacingMachinesToSettle(ctx, state, machineLogger)

	mu.Lock()
	defer mu.Unlock()
	assert.True(t, waited["replacing1"], "should wait for a machine that is mid-replace to settle")
	assert.False(t, waited["started1"], "should not wait on a machine that is already started")
	assert.False(t, waited["stopped1"], "should not wait on a machine that is already stopped")
}
