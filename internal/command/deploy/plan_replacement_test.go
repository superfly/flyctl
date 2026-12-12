package deploy

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestRecoveryRetainsSuccessfulReplacement(t *testing.T) {
	for _, tc := range []struct {
		name, originalState                                     string
		canary, readinessFailure, leaseFailure, missingAccepted bool
		ambiguous, createOnly, hidden, leaseHeld                bool
	}{
		{name: "still-leased-timeout-replace", originalState: "started", ambiguous: true, leaseHeld: true},
		{name: "accepted-timeout-replace", originalState: "started", ambiguous: true},
		{name: "accepted-timeout-create", originalState: "started", ambiguous: true, createOnly: true},
		{name: "hidden-after-timeout-replace", originalState: "started", ambiguous: true, hidden: true},
		{name: "hidden-after-timeout-create", originalState: "started", ambiguous: true, hidden: true, createOnly: true},
		{name: "partial-success", originalState: "started"},
		{name: "create-lease-failure", originalState: "started", leaseFailure: true},
		{name: "stopped", originalState: "stopped"},
		{name: "canary", originalState: "started", canary: true},
		{name: "missing canary", originalState: "started", canary: true, missingAccepted: true},
		{name: "readiness-failure", originalState: "started", readinessFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := withQuietIOStreams(context.Background())
			oldState := &AppState{}
			desired := &AppState{}
			suffixes := []string{"-a", "-b"}
			if tc.ambiguous {
				suffixes = suffixes[:1]
			}
			for _, suffix := range suffixes {
				id := t.Name() + suffix
				t.Cleanup(func() { healthChecksPassed.Delete(id) })
				oldState.Machines = append(oldState.Machines, &fly.Machine{ID: id, State: tc.originalState, HostStatus: fly.HostStatusOk, Config: &fly.MachineConfig{Image: "old"}})
				desired.Machines = append(desired.Machines, &fly.Machine{ID: id, State: "replacing", HostStatus: fly.HostStatusOk, Config: &fly.MachineConfig{Image: "new", Metadata: map[string]string{deployUpdateIDMetadataKey: id}, Mounts: []fly.MachineMount{{Name: "data", Path: "/data"}}}})
			}
			var mu sync.Mutex
			live := map[string]*fly.Machine{}
			for _, m := range oldState.Machines {
				clone := *m
				live[m.ID] = &clone
			}
			launches := 0
			destroyed := map[string]int{}
			leaseAcquisitions := map[string]int{}
			leases := map[string]string{}
			replacementReleases := map[string]int{}
			refreshes := 0
			firstReplacementReady := false
			canaryOmissions := 0
			expiredReleases := 0
			waitCalls := 0
			client := &mock.FlapsClient{
				AcquireLeaseFunc: func(_ context.Context, _, id string, _ *int) (*fly.MachineLease, error) {
					mu.Lock()
					leaseAcquisitions[id]++
					if tc.leaseFailure && id == "accepted-3" && leaseAcquisitions[id] == 1 {
						mu.Unlock()
						return nil, fmt.Errorf("lease temporarily unavailable")
					}
					if leases[id] != "" {
						if tc.leaseHeld {
							mu.Unlock()
							return nil, fmt.Errorf("lease currently held by launch")
						}
						t.Errorf("acquiring already held lease for %s", id)
					}
					leases[id] = "lease-" + id
					mu.Unlock()

					return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: "lease-" + id}}, nil
				},
				ReleaseLeaseFunc: func(_ context.Context, _, id, nonce string) error {
					mu.Lock()
					defer mu.Unlock()
					if live[id] != nil {
						if leases[id] != nonce {
							t.Errorf("release %s used nonce %q, held %q", id, nonce, leases[id])
						}
						if id == "accepted-1" {
							replacementReleases[id]++
						}
					}
					delete(leases, id)
					if tc.name == "partial-success" && id == "accepted-3" {
						expiredReleases++
						return &flaps.FlapsError{ResponseStatusCode: 404, OriginalError: fmt.Errorf("lease not found")}
					}

					return nil
				},
				RefreshLeaseFunc: func(_ context.Context, _, id string, _ *int, nonce string) (*fly.MachineLease, error) {
					return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: nonce}}, nil
				},
				DestroyFunc: func(_ context.Context, _ string, in fly.RemoveMachineInput, _ string) error {
					mu.Lock()
					defer mu.Unlock()
					if tc.readinessFailure && in.ID == oldState.Machines[1].ID && !firstReplacementReady {
						t.Error("destroyed the second Machine while the first replacement was still starting")
					}
					destroyed[in.ID]++
					delete(live, in.ID)
					delete(leases, in.ID)

					return nil
				},
				LaunchFunc: func(_ context.Context, _ string, in fly.LaunchMachineInput) (*fly.Machine, error) {
					mu.Lock()
					defer mu.Unlock()
					launches++
					if launches == 2 && !tc.readinessFailure {
						return nil, &flaps.FlapsError{ResponseStatusCode: 429, OriginalError: fmt.Errorf("rate limited")}
					}
					if launches > 3 {
						return nil, fmt.Errorf("unexpected duplicate launch")
					}
					if in.SkipLaunch != (tc.originalState == "stopped") {
						t.Errorf("SkipLaunch = %v for original %s Machine", in.SkipLaunch, tc.originalState)
					}
					cfg := *in.Config
					cfg.Mounts = []fly.MachineMount{{Name: "data", Path: "/data", Volume: fmt.Sprintf("vol-%d", launches)}}
					m := &fly.Machine{ID: fmt.Sprintf("accepted-%d", launches), State: tc.originalState, HostStatus: fly.HostStatusOk, Config: &cfg}
					if tc.readinessFailure && launches == 1 {
						m.State = "starting"
					}
					if in.LeaseTTL > 0 {
						m.LeaseNonce = "launch-" + m.ID
						leases[m.ID] = m.LeaseNonce
					}
					live[m.ID] = m
					if tc.ambiguous && launches == 1 {
						// The lease nonce is lost with the response. Model expiry before recovery.
						if !tc.leaseHeld {
							delete(leases, m.ID)
						}
						return nil, &flaps.FlapsError{ResponseStatusCode: 408, OriginalError: fmt.Errorf("upstream timeout after commit")}
					}

					return m, nil
				},
				ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
					mu.Lock()
					defer mu.Unlock()
					refreshes++
					if tc.readinessFailure && refreshes == 2 {
						// The first replacement is ready only on the final retry.
						live["accepted-1"].State = "started"
					}
					var result []*fly.Machine
					for _, m := range live {
						if tc.hidden && m.ID == "accepted-1" {
							continue
						}
						if tc.canary && canaryOmissions < 2 && m.ID == "accepted-1" {
							canaryOmissions++
							continue
						}
						clone := *m
						clone.LeaseNonce = ""
						result = append(result, &clone)
					}

					return result, nil
				},
				WaitFunc: func(ctx context.Context, _, id string, _ ...flaps.WaitOption) error {
					mu.Lock()
					waitCalls++
					stillStarting := tc.readinessFailure && id == "accepted-1" && refreshes < 2
					if tc.readinessFailure && id == "accepted-1" && !stillStarting {
						firstReplacementReady = true
					}
					mu.Unlock()
					if stillStarting {
						<-ctx.Done()
						return ctx.Err()
					}

					return nil
				},
				StartFunc: func(context.Context, string, string, string) (*fly.MachineStartResponse, error) {
					t.Error("recovery must not explicitly start a Machine")
					return &fly.MachineStartResponse{}, nil
				},
				GetProcessesFunc: func(context.Context, string, string) (fly.MachinePsResponse, error) {
					return fly.MachinePsResponse{}, nil
				},
				GetFunc: func(_ context.Context, _, id string) (*fly.Machine, error) {
					mu.Lock()
					defer mu.Unlock()
					if tc.missingAccepted && canaryOmissions > 0 && id == "accepted-1" {
						return nil, fmt.Errorf("missing accepted canary")
					}
					m, ok := live[id]
					if !ok {
						return nil, fmt.Errorf("missing %s", id)
					}
					clone := *m

					return &clone, nil
				},
			}
			ctx = flapsutil.NewContextWithClient(ctx, client)
			md := &machineDeployment{flapsClient: client, io: iostreams.FromContext(ctx), app: &flaps.App{Name: "test"}, appConfig: &appconfig.Config{AppName: "test", Mounts: []appconfig.Mount{{Source: "data", Destination: "/data"}}}, img: "new", maxUnavailable: 1, deployRetries: 1, waitTimeout: time.Second, leaseTimeout: time.Minute, leaseDelayBetween: time.Hour}
			settings := updateMachineSettings{pushForward: true, skipHealthChecks: !tc.readinessFailure, skipSmokeChecks: true}
			current := oldState
			if tc.createOnly {
				current = &AppState{}
				delete(live, oldState.Machines[0].ID)
			}
			if tc.canary {
				require.NoError(t, md.updateMachinesWRecovery(ctx, &AppState{Machines: oldState.Machines[:1]}, oldState, &AppState{Machines: desired.Machines[:1]}, nil, settings))
				var err error
				current, err = md.appState(ctx, oldState)
				require.NoError(t, err)
			}
			err := md.updateMachinesWRecovery(ctx, oldState, current, desired, nil, settings)
			if tc.ambiguous {
				require.Equal(t, 1, launches)
				if tc.leaseHeld {
					require.Error(t, err)
					require.Equal(t, "launch-accepted-1", leases["accepted-1"])
				} else if tc.hidden {
					require.ErrorContains(t, err, "could not confirm Machine")
				} else {
					require.NoError(t, err)
				}
				require.Len(t, live, 1)
				require.NotNil(t, live["accepted-1"])

				return
			}
			if tc.missingAccepted {
				require.ErrorContains(t, err, "missing accepted canary")
				require.Equal(t, 1, launches)
				require.Zero(t, destroyed["accepted-1"])
				return
			}
			require.NoError(t, err)
			if tc.canary {
				require.Equal(t, 2, canaryOmissions)
			}
			if tc.name == "partial-success" {
				require.Equal(t, 1, expiredReleases)
			}
			expectedLaunches := 3
			if tc.readinessFailure {
				expectedLaunches = 2
				require.Greater(t, waitCalls, 3, "readiness must run again on the accepted Machine")
			}
			if tc.leaseFailure {
				require.Equal(t, 2, leaseAcquisitions["accepted-3"], "retry the failed lease on the same accepted Machine")

			}
			require.Equal(t, expectedLaunches, launches, "never duplicate an accepted replacement")
			require.Positive(t, leaseAcquisitions["accepted-1"], "recovery acquires a fresh lease on the replacement")
			require.Equal(t, 1+leaseAcquisitions["accepted-1"], replacementReleases["accepted-1"], "release both launch and recovery leases")
			require.Empty(t, leases, "release every lease on live Machines, including successful creates")
			require.Len(t, live, 2, "retry must not duplicate a successful replacement")
			require.Zero(t, destroyed["accepted-1"], "retry must not destroy an accepted replacement")
			require.Equal(t, t.Name()+"-a", oldState.Machines[0].ID)
			require.Equal(t, tc.originalState, oldState.Machines[0].State)
		})
	}
}

func TestRollingSiblingCancellationDoesNotReplayLaunch(t *testing.T) {
	ctx, cancel := context.WithTimeout(withQuietIOStreams(context.Background()), 5*time.Second)
	defer cancel()
	committed := make(chan struct{})
	var acceptedCalls, refreshes int
	client := &mock.FlapsClient{
		GetFunc: func(context.Context, string, string) (*fly.Machine, error) { return nil, flaps.ErrFlapsNotFound },
		LaunchFunc: func(ctx context.Context, _ string, in fly.LaunchMachineInput) (*fly.Machine, error) {
			if in.Config.Metadata[deployUpdateIDMetadataKey] == "accepted" {
				acceptedCalls++
				if acceptedCalls == 1 {
					close(committed)
				}
				<-ctx.Done()

				return nil, ctx.Err()
			}
			select {
			case <-committed:
			case <-ctx.Done():
				return nil, ctx.Err()
			}

			return nil, &flaps.FlapsError{ResponseStatusCode: 429, OriginalError: fmt.Errorf("rate limited sibling")}
		},
		ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) { refreshes++; return nil, nil },
	}
	ctx = flapsutil.NewContextWithClient(ctx, client)
	md := &machineDeployment{apiClient: replacementWebClient(), flapsClient: client, app: &flaps.App{Name: "test"}, io: iostreams.FromContext(ctx), maxUnavailable: 2, deployRetries: 1}
	desired := &AppState{}
	for _, tag := range []string{"accepted", "rejected"} {
		id := t.Name() + tag
		t.Cleanup(func() { healthChecksPassed.Delete(id) })
		desired.Machines = append(desired.Machines, &fly.Machine{ID: id, State: "started", Config: &fly.MachineConfig{Metadata: map[string]string{deployUpdateIDMetadataKey: tag}}})
	}
	err := md.updateMachinesWRecovery(ctx, desired, &AppState{}, desired, nil, updateMachineSettings{outerMachines: map[string]*fly.Machine{}, pushForward: true, skipHealthChecks: true, skipSmokeChecks: true})
	require.Error(t, err)
	require.NoError(t, ctx.Err())
	require.Equal(t, 1, acceptedCalls)
	require.GreaterOrEqual(t, refreshes, 2)
}

func TestCreateFirstReplacementCutover(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state string
		fault string
		want  []string
	}{
		{"admission denied", "started", "deny", []string{"launch"}},
		{"unreachable host", "started", "", []string{"launch", "wait", "destroy", "start", "uncordon"}},
		{"preserve stopped", "stopped", "", []string{"launch", "wait", "destroy", "uncordon"}},
		{"launch response lost", "started", "launch", []string{"launch", "wait", "destroy", "start", "uncordon"}},
		{"staging canceled", "started", "stage-cancel", []string{"launch", "wait", "cleanup"}},
		{"deletion unconfirmed", "started", "delete-denied", []string{"launch", "wait", "destroy"}},
		{"destroy response lost", "started", "destroy", []string{"launch", "wait", "destroy", "destroy", "start", "uncordon"}},
		{"parent canceled after delete", "started", "parent-cancel", []string{"launch", "wait", "destroy", "start", "uncordon"}},
		{"restore schedule", "stopped", "schedule", []string{"launch", "wait", "destroy", "restore", "wait", "uncordon"}},
		{"restore schedule and start", "started", "schedule", []string{"launch", "wait", "destroy", "restore", "wait", "start", "uncordon"}},
		{"fresh deploy after uncordon failure", "started", "exit", []string{"launch", "wait", "destroy", "start", "uncordon", "uncordon"}},
		{"activation retry", "started", "uncordon", []string{"launch", "wait", "destroy", "start", "uncordon", "uncordon"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, cancelParent := context.WithCancel(t.Context())
			defer cancelParent()
			ctx := withQuietIOStreams(parent)
			original := &fly.Machine{
				ID: t.Name(), Region: "syd", State: tc.state, HostStatus: fly.HostStatusUnreachable,
				IncompleteConfig: &fly.MachineConfig{Image: "old"},
			}
			t.Cleanup(func() { healthChecksPassed.Delete(original.ID) })
			desired := *original
			desired.State = "replacing"
			desired.Config = &fly.MachineConfig{Image: "new", Metadata: map[string]string{deployUpdateIDMetadataKey: t.Name()}}
			if tc.fault == "schedule" {
				desired.Config.Schedule = "hourly"
			}
			oldState := &AppState{Machines: []*fly.Machine{original}}
			newState := &AppState{Machines: []*fly.Machine{&desired}}
			var calls []string
			var replacement *fly.Machine
			originalDeleted := false
			failedUncordon := false
			leaseRecoveries := 0
			timeout := &flaps.FlapsError{ResponseStatusCode: 408, OriginalError: fmt.Errorf("upstream timeout")}
			client := &mock.FlapsClient{
				LaunchFunc: func(_ context.Context, _ string, input fly.LaunchMachineInput) (*fly.Machine, error) {
					calls = append(calls, "launch")
					require.True(t, input.SkipLaunch)
					require.True(t, input.SkipServiceRegistration)
					require.Positive(t, input.LeaseTTL)
					require.Empty(t, input.Config.Schedule)
					require.Equal(t, fmt.Sprintf("%s:%t", original.ID, tc.state == fly.MachineStateStarted), input.Config.Metadata[replacementKey])
					require.False(t, originalDeleted)
					if tc.fault == "deny" {
						return nil, &flaps.FlapsError{ResponseStatusCode: 403, OriginalError: fmt.Errorf("Sydney admission denied")}
					}
					replacement = &fly.Machine{ID: "replacement", State: "stopped", Config: input.Config, LeaseNonce: "launch-lease", Cordoned: true}
					if tc.fault == "launch" {
						return nil, timeout
					}

					return replacement, nil
				},
				ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
					var live []*fly.Machine
					if !originalDeleted {
						copy := *original
						live = append(live, &copy)
					}
					if replacement != nil {
						copy := *replacement
						copy.LeaseNonce = ""
						live = append(live, &copy)
					}

					return live, nil
				},
				AcquireLeaseFunc: func(_ context.Context, _, id string, _ *int) (*fly.MachineLease, error) {
					require.Equal(t, "replacement", id)
					return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: "recovery-lease"}}, nil
				},
				RefreshLeaseFunc: func(_ context.Context, _, id string, _ *int, nonce string) (*fly.MachineLease, error) {
					require.Equal(t, "replacement", id)
					require.Empty(t, nonce)
					leaseRecoveries++
					if leaseRecoveries == 1 {
						return nil, &flaps.FlapsError{ResponseStatusCode: 409, OriginalError: fmt.Errorf("lease currently held by launch")}
					}

					return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: "recovery-lease"}}, nil
				},
				ReleaseLeaseFunc: func(_ context.Context, _, id, nonce string) error {
					require.Equal(t, "replacement", id)
					require.NotEmpty(t, nonce)
					return nil
				},
				WaitFunc: func(_ context.Context, _, id string, _ ...flaps.WaitOption) error {
					calls = append(calls, "wait")
					require.Equal(t, "replacement", id)
					if tc.fault == "stage-cancel" {
						cancelParent()

						return context.Canceled
					}

					return nil
				},
				DestroyFunc: func(_ context.Context, _ string, input fly.RemoveMachineInput, nonce string) error {
					if input.ID == "replacement" {
						calls = append(calls, "cleanup")
						require.Equal(t, "stage-cancel", tc.fault)
						require.NotEmpty(t, nonce)
						return nil
					}
					calls = append(calls, "destroy")
					require.Equal(t, original.ID, input.ID)
					require.True(t, input.Kill)
					require.Empty(t, nonce)
					if tc.fault == "delete-denied" {
						return &flaps.FlapsError{ResponseStatusCode: http.StatusForbidden, OriginalError: fmt.Errorf("deletion denied")}
					}
					if originalDeleted {
						return &flaps.FlapsError{ResponseStatusCode: 404, OriginalError: fmt.Errorf("already deleted")}
					}
					originalDeleted = true
					if tc.fault == "parent-cancel" {
						cancelParent()
					}
					if tc.fault == "destroy" {
						return timeout
					}

					return nil
				},
				UpdateFunc: func(_ context.Context, _ string, input fly.LaunchMachineInput, nonce string) (*fly.Machine, error) {
					calls = append(calls, "restore")
					require.True(t, originalDeleted)
					require.True(t, input.SkipLaunch)
					require.Equal(t, "replacement", input.ID)
					require.Equal(t, "hourly", input.Config.Schedule)
					require.NotEmpty(t, nonce)
					replacement.Config = input.Config

					return replacement, nil
				},
				StartFunc: func(callCtx context.Context, _, id, nonce string) (*fly.MachineStartResponse, error) {
					calls = append(calls, "start")
					require.NoError(t, callCtx.Err())
					require.Equal(t, "replacement", id)
					require.NotEmpty(t, nonce)
					require.True(t, originalDeleted)
					require.True(t, replacement.Cordoned)
					replacement.State = "started"

					return &fly.MachineStartResponse{}, nil
				},
				DeleteMetadataFunc: func(context.Context, string, string, string) error { return nil },
				UncordonFunc: func(_ context.Context, _, id, nonce string) error {
					calls = append(calls, "uncordon")
					require.Equal(t, "replacement", id)
					require.NotEmpty(t, nonce)
					require.True(t, originalDeleted)
					if tc.fault == "exit" && !failedUncordon {
						failedUncordon = true

						return fmt.Errorf("uncordon refused")
					}
					if tc.fault == "uncordon" && !failedUncordon {
						failedUncordon = true
						return timeout
					}
					replacement.Cordoned = false

					return nil
				},
			}
			ctx = flapsutil.NewContextWithClient(ctx, client)
			md := &machineDeployment{
				apiClient:   replacementWebClient(),
				flapsClient: client, io: iostreams.FromContext(ctx), app: &flaps.App{Name: "test"},
				appConfig: &appconfig.Config{AppName: "test"}, img: "new", maxUnavailable: 1,
				waitTimeout: time.Second, leaseTimeout: time.Minute,
			}
			err := md.updateMachinesWRecovery(ctx, oldState, oldState, newState, nil, updateMachineSettings{
				pushForward: tc.fault != "exit" && tc.fault != "deny" && tc.fault != "delete-denied", skipHealthChecks: true, skipSmokeChecks: true,
			})
			switch tc.fault {
			case "exit":
				require.ErrorContains(t, err, "uncordon refused")
				require.True(t, originalDeleted)
				require.True(t, replacement.Cordoned)
				require.Equal(t, fly.MachineStateStarted, replacement.State)
				client.ListFlyAppsMachinesFunc = func(context.Context, string) ([]*fly.Machine, *fly.Machine, error) {
					return []*fly.Machine{replacement}, nil, nil
				}
				client.GetFunc = func(_ context.Context, _, id string) (*fly.Machine, error) {
					if id == replacement.ID {
						return replacement, nil
					}
					require.Equal(t, original.ID, id)

					return &fly.Machine{ID: id, State: fly.MachineStateDestroyed}, nil
				}
				fresh := &machineDeployment{
					apiClient:   md.apiClient,
					flapsClient: client, io: md.io, app: md.app, appConfig: md.appConfig,
					waitTimeout: time.Second, leaseTimeout: time.Minute,
				}
				require.NoError(t, fresh.setMachinesForDeployment(ctx))
				require.Len(t, fresh.machineSet.GetMachines(), 1)
				require.False(t, replacement.Cordoned)
				require.NotContains(t, fresh.machineSet.GetMachines()[0].Machine().Config.Metadata, replacementKey)
			case "deny":
				require.ErrorContains(t, err, "Sydney admission denied")
				require.False(t, originalDeleted)
				require.Nil(t, replacement)
			case "delete-denied":
				require.ErrorContains(t, err, "destroying original Machine")
				require.False(t, originalDeleted)
				require.True(t, replacement.Cordoned)
				require.Equal(t, "stopped", replacement.State)
			case "stage-cancel":
				require.ErrorIs(t, err, context.Canceled)
				require.False(t, originalDeleted)
			default:
				require.NoError(t, err)
				require.True(t, originalDeleted)
				require.False(t, replacement.Cordoned)
				require.Equal(t, tc.state, replacement.State)
			}
			if tc.fault == "launch" {
				require.Equal(t, 2, leaseRecoveries)
			}
			require.Equal(t, tc.want, calls)
		})
	}
}

func TestCreateFirstReplacementUsesHeldLeaseAndFinishesCutover(t *testing.T) {
	ctx := withQuietIOStreams(t.Context())
	timeout := &flaps.FlapsError{ResponseStatusCode: http.StatusRequestTimeout, OriginalError: fmt.Errorf("upstream timeout")}
	original := &fly.Machine{
		ID: "original", State: fly.MachineStateStarted, HostStatus: fly.HostStatusOk,
		Config: &fly.MachineConfig{Image: "old"},
	}
	var destroyCalls, startCalls, uncordonCalls int
	client := &mock.FlapsClient{
		AcquireLeaseFunc: func(context.Context, string, string, *int) (*fly.MachineLease, error) {
			return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: "original-lease"}}, nil
		},
		LaunchFunc: func(_ context.Context, _ string, input fly.LaunchMachineInput) (*fly.Machine, error) {
			require.Empty(t, input.ID)

			return &fly.Machine{ID: "replacement", State: fly.MachineStateStopped, Config: input.Config, LeaseNonce: "replacement-lease", Cordoned: true}, nil
		},
		WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error { return nil },
		DestroyFunc: func(_ context.Context, _ string, input fly.RemoveMachineInput, nonce string) error {
			require.Equal(t, "original", input.ID)
			require.Equal(t, "original-lease", nonce)
			destroyCalls++
			if destroyCalls == 1 {
				return timeout
			}

			return &flaps.FlapsError{ResponseStatusCode: http.StatusNotFound, OriginalError: fmt.Errorf("already deleted")}
		},
		StartFunc: func(context.Context, string, string, string) (*fly.MachineStartResponse, error) {
			startCalls++
			switch startCalls {
			case 1:
				return nil, timeout
			case 2:
				return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusConflict, OriginalError: fmt.Errorf("machine still attempting to start")}
			}

			return &fly.MachineStartResponse{}, nil
		},
		DeleteMetadataFunc: func(context.Context, string, string, string) error { return nil },
		UncordonFunc: func(context.Context, string, string, string) error {
			uncordonCalls++
			if uncordonCalls == 1 {
				return timeout
			}

			return nil
		},
		ReleaseLeaseFunc: func(context.Context, string, string, string) error { return nil },
	}
	lm := machine.NewLeasableMachine(client, iostreams.FromContext(ctx), "test", original, false)
	require.NoError(t, lm.AcquireLease(ctx, time.Minute))
	require.True(t, lm.HasLease())
	require.Empty(t, lm.Machine().LeaseNonce)
	entry := &machineUpdateEntry{
		leasableMachine: lm,
		launchInput: &fly.LaunchMachineInput{
			ID: original.ID, Config: &fly.MachineConfig{Image: "new"},
		},
	}
	md := &machineDeployment{
		apiClient:   replacementWebClient(),
		flapsClient: client, io: iostreams.FromContext(ctx), app: &flaps.App{Name: "test"},
		waitTimeout: 5 * time.Second, leaseTimeout: time.Minute,
	}

	require.NoError(t, md.updateMachineByReplace(ctx, entry))
	require.Equal(t, "replacement", entry.leasableMachine.Machine().ID)
	require.Equal(t, fly.MachineStateStarted, entry.leasableMachine.Machine().State)
	require.Equal(t, 2, destroyCalls)
	require.Equal(t, 3, startCalls)
	require.Equal(t, 2, uncordonCalls)
}

func TestRecoverStagedReplacementAfterProcessExit(t *testing.T) {
	for _, state := range []string{fly.MachineStateStopped, "starting"} {
		t.Run(state, func(t *testing.T) {
			ctx := withQuietIOStreams(t.Context())
			replacement := &fly.Machine{
				ID: "replacement", State: state, Cordoned: true,
				Config: &fly.MachineConfig{Metadata: replacementMetadata(nil, "original", true)},
			}
			var startCalls, waitCalls, uncordonCalls int
			client := &mock.FlapsClient{
				GetFunc: func(_ context.Context, _, id string) (*fly.Machine, error) {
					if id == replacement.ID {
						return replacement, nil
					}
					require.Equal(t, "original", id)
					return nil, flaps.ErrFlapsNotFound
				},
				AcquireLeaseFunc: func(context.Context, string, string, *int) (*fly.MachineLease, error) {
					return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: "replacement-lease"}}, nil
				},
				WaitFunc: func(_ context.Context, _, id string, _ ...flaps.WaitOption) error {
					require.Equal(t, replacement.ID, id)
					waitCalls++

					return nil
				},
				StartFunc: func(context.Context, string, string, string) (*fly.MachineStartResponse, error) {
					startCalls++

					return &fly.MachineStartResponse{}, nil
				},
				DeleteMetadataFunc: func(context.Context, string, string, string) error { return nil },
				UncordonFunc: func(context.Context, string, string, string) error {
					uncordonCalls++

					return nil
				},
				ReleaseLeaseFunc: func(context.Context, string, string, string) error { return nil },
			}
			md := &machineDeployment{
				apiClient:   replacementWebClient(),
				flapsClient: client, io: iostreams.FromContext(ctx), app: &flaps.App{Name: "test"},
				appConfig: &appconfig.Config{AppName: "test"}, waitTimeout: time.Second, leaseTimeout: time.Minute,
			}

			machines, err := md.recoverStagedReplacements(ctx, []*fly.Machine{replacement})
			require.NoError(t, err)
			require.Len(t, machines, 1)
			require.Equal(t, fly.MachineStateStarted, machines[0].State)
			require.False(t, machines[0].Cordoned)
			require.NotContains(t, machines[0].Config.Metadata, replacementKey)
			if state == "starting" {
				require.Zero(t, startCalls)
				require.Equal(t, 1, waitCalls)
			} else {
				require.Equal(t, 1, startCalls)
				require.Zero(t, waitCalls)
			}
			require.Equal(t, 1, uncordonCalls)
		})
	}
}

func TestRecoverStagedReplacementKeepsActiveOriginal(t *testing.T) {
	ctx := withQuietIOStreams(t.Context())
	original := &fly.Machine{ID: "original", State: fly.MachineStateStarted, Config: &fly.MachineConfig{}}
	replacement := &fly.Machine{
		ID: "replacement", State: fly.MachineStateStopped, Cordoned: true,
		Config: &fly.MachineConfig{Metadata: replacementMetadata(nil, original.ID, true)},
	}
	client := &mock.FlapsClient{
		GetFunc: func(_ context.Context, _, id string) (*fly.Machine, error) {
			if id == replacement.ID {
				return replacement, nil
			}
			return original, nil
		},
		AcquireLeaseFunc: func(context.Context, string, string, *int) (*fly.MachineLease, error) {
			return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: "replacement-lease"}}, nil
		},
		DestroyFunc: func(_ context.Context, _ string, input fly.RemoveMachineInput, nonce string) error {
			require.Equal(t, replacement.ID, input.ID)
			require.Equal(t, "replacement-lease", nonce)

			return nil
		},
		ReleaseLeaseFunc: func(context.Context, string, string, string) error { return nil },
	}
	md := &machineDeployment{
		apiClient:   replacementWebClient(),
		flapsClient: client, io: iostreams.FromContext(ctx), app: &flaps.App{Name: "test"},
		waitTimeout: time.Second, leaseTimeout: time.Minute,
	}

	md.appConfig = &appconfig.Config{AppName: "test"}
	_, err := md.recoverStagedReplacements(ctx, []*fly.Machine{replacement})
	require.ErrorContains(t, err, "original Machine still present")
	other := *replacement
	other.ID = "other"
	md.onlyMachines = map[string]bool{replacement.ID: true}
	_, err = md.recoverStagedReplacements(ctx, []*fly.Machine{replacement, &other})
	require.ErrorContains(t, err, "multiple replacements")
	md.onlyMachines = nil
	machines, err := md.recoverStagedReplacements(ctx, []*fly.Machine{original, replacement})
	require.NoError(t, err)
	require.Equal(t, []*fly.Machine{original}, machines)
}

func TestSpotReplacementKeepsDeleteFirstBehavior(t *testing.T) {
	ctx := withQuietIOStreams(t.Context())
	io := iostreams.FromContext(ctx)
	original := &fly.Machine{
		ID: "original", State: fly.MachineStateStarted, LeaseNonce: "original-lease",
		Config: &fly.MachineConfig{Image: "old", Spot: &fly.MachineSpot{MaxPriceFraction: 0.5}},
	}
	destroyed := false
	client := &mock.FlapsClient{
		DestroyFunc: func(context.Context, string, fly.RemoveMachineInput, string) error {
			destroyed = true
			return nil
		},
		LaunchFunc: func(_ context.Context, _ string, input fly.LaunchMachineInput) (*fly.Machine, error) {
			require.True(t, destroyed)
			require.False(t, input.SkipLaunch)
			return &fly.Machine{ID: "replacement", State: fly.MachineStateStarted, LeaseNonce: "replacement-lease", Config: input.Config}, nil
		},
		ReleaseLeaseFunc: func(context.Context, string, string, string) error { return nil },
	}
	md := &machineDeployment{flapsClient: client, io: io, app: &flaps.App{Name: "test"}}
	lm := machine.NewLeasableMachine(client, io, "test", original, false)
	entry := &machineUpdateEntry{
		leasableMachine: lm,
		launchInput: &fly.LaunchMachineInput{
			Config: &fly.MachineConfig{Image: "new", Spot: &fly.MachineSpot{MaxPriceFraction: 0.5}},
		},
	}

	require.NoError(t, md.updateMachineByReplace(ctx, entry))
	require.Equal(t, "replacement", entry.leasableMachine.Machine().ID)
}

func TestConcurrentReplacementSelectsOneSuccessor(t *testing.T) {
	ctx := withQuietIOStreams(t.Context())
	var mu sync.Mutex
	bothReady := make(chan struct{})
	deletes := 0
	live := map[string]*fly.Machine{}
	starts := []string{}
	client := &mock.FlapsClient{
		LaunchFunc: func(_ context.Context, _ string, in fly.LaunchMachineInput) (*fly.Machine, error) {
			m := &fly.Machine{ID: in.Config.Image, Config: in.Config, State: "stopped", Cordoned: true, LeaseNonce: "lease"}
			mu.Lock()
			live[m.ID] = m
			mu.Unlock()
			return m, nil
		},
		WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error { return nil },
		DestroyFunc: func(deleteCtx context.Context, _ string, in fly.RemoveMachineInput, _ string) error {
			if in.ID != "old" {
				delete(live, in.ID)
				return nil
			}
			mu.Lock()
			deletes++
			if deletes == 2 {
				close(bothReady)
			}
			mu.Unlock()
			select {
			case <-bothReady:
			case <-deleteCtx.Done():
				return deleteCtx.Err()
			}

			return nil
		},
		StartFunc: func(_ context.Context, _, id, _ string) (*fly.MachineStartResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			starts = append(starts, id)
			live[id].State = "started"
			return &fly.MachineStartResponse{}, nil
		},
		UncordonFunc: func(_ context.Context, _, id, _ string) error {
			mu.Lock()
			defer mu.Unlock()
			live[id].Cordoned = false
			return nil
		},
		DeleteMetadataFunc: func(_ context.Context, _, id, key string) error {
			mu.Lock()
			defer mu.Unlock()
			delete(live[id].Config.Metadata, key)
			return nil
		},
		ReleaseLeaseFunc: func(context.Context, string, string, string) error { return nil },
		AcquireLeaseFunc: func(context.Context, string, string, *int) (*fly.MachineLease, error) {
			return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: "new"}}, nil
		},
		GetFunc: func(_ context.Context, _, id string) (*fly.Machine, error) {
			if id == "old" {
				return nil, flaps.ErrFlapsNotFound
			}
			return live[id], nil
		},
	}
	db := replacementWebClient()
	fresh := func() *machineDeployment {
		return &machineDeployment{apiClient: db, flapsClient: client, io: iostreams.FromContext(ctx), app: &flaps.App{Name: "test"}, appConfig: &appconfig.Config{AppName: "test"}, waitTimeout: 10 * time.Second, leaseTimeout: time.Minute}
	}
	a, b := fresh(), fresh()
	replace := func(md *machineDeployment, image string) error {
		_, err := md.replaceMachineCreateFirst(ctx, "old", nil, fly.LaunchMachineInput{Config: &fly.MachineConfig{Image: image}})
		return err
	}
	done := make(chan error, 2)
	go func() { done <- replace(a, "stale") }()
	go func() { done <- replace(b, "winner") }()
	first, second := <-done, <-done
	t.Logf("deletes=%d errors=%v/%v starts=%v", deletes, first, second, starts)
	require.Len(t, starts, 1)
	require.True(t, (first == nil) != (second == nil))
	require.Equal(t, 2, deletes)
	winner := live[starts[0]]
	loser := live["stale"]
	if winner == loser {
		loser = live["winner"]
	}
	require.True(t, loser.Cordoned)
	require.Equal(t, "stopped", loser.State)
	_, err := fresh().recoverStagedReplacements(ctx, []*fly.Machine{loser})
	require.ErrorContains(t, err, "already replaced")
	kept, err := fresh().recoverStagedReplacements(ctx, []*fly.Machine{loser, winner})
	require.NoError(t, err)
	require.Equal(t, []*fly.Machine{winner}, kept)
	require.Len(t, live, 1)
	require.Len(t, starts, 1)
}
