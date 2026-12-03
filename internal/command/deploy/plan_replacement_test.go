package deploy

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flapsutil"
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
	md := &machineDeployment{flapsClient: client, app: &flaps.App{Name: "test"}, io: iostreams.FromContext(ctx), maxUnavailable: 2, deployRetries: 1}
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
