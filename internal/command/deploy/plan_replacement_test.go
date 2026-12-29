package deploy

import (
	"context"
	"fmt"
	"io"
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
		ambiguous, createOnly, hidden, leaseHeld, superseded    bool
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
		{name: "superseded canary", originalState: "started", canary: true, superseded: true},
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
					if tc.superseded {
						m.Version = "accepted"
					}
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
					if tc.superseded {
						// The first replacement has been released. Its next
						// update keeps the tag but changes the image.
						m := *live["accepted-1"]
						m.Version = "other"
						m.Config = machine.CloneConfig(m.Config)
						m.Config.Image = "other"
						live[m.ID] = &m
					}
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
			if !tc.createOnly && !tc.canary {
				md.strategy = "rolling"
			}
			settings := updateMachineSettings{pushForward: true, skipHealthChecks: !tc.readinessFailure, skipSmokeChecks: true}
			current := oldState
			if tc.createOnly {
				current = &AppState{}
				delete(live, oldState.Machines[0].ID)
			}
			if tc.canary {
				md.strategy = "canary"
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
			if tc.missingAccepted || tc.superseded {
				if tc.superseded {
					require.ErrorContains(t, err, "superseded")
					require.Empty(t, leases)
				} else {
					require.ErrorContains(t, err, "missing accepted canary")
				}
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

func TestCreateFirstReplacementCutover(t *testing.T) {
	const digest = "sha256:f107dbfaa732063b31ee94aa728c4f5648a672259fd62bfaa245f9b7a53b5479"
	for _, tc := range []struct {
		name  string
		state string
		fault string
		want  []string
	}{
		{"Compose without retries", "started", "compose", []string{"launch", "wait", "destroy", "start", "uncordon"}},
		{"admission denied", "started", "deny", []string{"launch"}},
		{"unreachable host", "started", "", []string{"launch", "wait", "destroy", "start", "uncordon"}},
		{"preserve stopped", "stopped", "", []string{"launch", "wait", "destroy", "uncordon"}},
		{"launch response lost", "started", "launch", []string{"launch", "wait", "destroy", "start", "uncordon"}},
		{"another deploy deleted original", "started", "missing", []string{"launch", "wait", "destroy"}},
		{"deletion unconfirmed", "started", "delete-denied", []string{"launch", "wait", "destroy", "destroy"}},
		{"timeout then missing", "started", "timeout-missing", []string{"launch", "wait", "destroy", "destroy"}},
		{"bad gateway then missing", "started", "gateway-missing", []string{"launch", "wait", "destroy", "destroy"}},
		{"destroy response lost across deploy retry", "started", "destroy", []string{"launch", "wait", "destroy", "destroy", "destroy", "start", "uncordon"}},
		{"rolling destroy response lost", "started", "rolling-destroy", []string{"launch", "wait", "destroy", "destroy", "destroy", "start", "uncordon"}},
		{"lost reply without deploy retries", "started", "eof", []string{"launch", "wait", "destroy", "destroy", "start", "uncordon"}},
		{"restore schedule", "stopped", "schedule", []string{"launch", "wait", "destroy", "restore", "wait", "uncordon"}},
		{"running scheduled", "started", "schedule", []string{"launch", "wait", "destroy", "restore", "wait", "start", "uncordon"}},
		{"rolling lease throttled", "started", "throttle", []string{"launch", "wait", "destroy", "start", "start", "uncordon"}},
		{"rolling lease throttling persists", "started", "exhausted", []string{"launch", "wait", "destroy", "start"}},
		{"activation retry", "started", "uncordon", []string{"launch", "wait", "destroy", "start", "uncordon", "uncordon"}},
		{"activation after lease retry", "started", "lease-uncordon", []string{"launch", "wait", "destroy", "start", "uncordon", "uncordon"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := withQuietIOStreams(t.Context())
			original := &fly.Machine{
				ID: t.Name(), Region: "syd", State: tc.state, HostStatus: fly.HostStatusUnreachable,
				IncompleteConfig: &fly.MachineConfig{Image: "old"},
			}
			retryLease := tc.fault == "lease-uncordon"
			originalLeases := 0
			if retryLease {
				original.HostStatus = fly.HostStatusOk
				original.Config = original.IncompleteConfig
			}
			t.Cleanup(func() { healthChecksPassed.Delete(original.ID) })
			desired := *original
			desired.State = "replacing"
			desired.Config = &fly.MachineConfig{Image: "new", Metadata: map[string]string{deployUpdateIDMetadataKey: t.Name()}}
			if tc.fault == "compose" {
				desired.Config.Metadata = map[string]string{fly.MachineConfigMetadataKeyFlyReleaseId: "attempt"}
				desired.Config.Containers = []*fly.ContainerConfig{{Name: "app", Image: "web:2"}}
			}
			if tc.fault == "schedule" {
				desired.Config.Schedule = "hourly"
			}
			oldState := &AppState{Machines: []*fly.Machine{original}}
			newState := &AppState{Machines: []*fly.Machine{&desired}}
			throttle := tc.fault == "throttle" || tc.fault == "exhausted"
			var recoveryChecks int
			if throttle {
				// Two reachable siblings require lease verification before resuming cutover.
				for _, suffix := range []string{"-a", "-b"} {
					id := t.Name() + suffix
					t.Cleanup(func() { healthChecksPassed.Delete(id) })
					sibling := &fly.Machine{ID: id, State: "started", Region: "syd", HostStatus: fly.HostStatusOk, Version: "v1", Config: &fly.MachineConfig{Image: "new"}}
					planned := *sibling
					oldState.Machines = append(oldState.Machines, sibling)
					newState.Machines = append(newState.Machines, &planned)
				}
			}
			var calls []string
			var replacement *fly.Machine
			originalDeleted := false
			failedUncordon := false
			leaseRecoveries := 0
			deleteAttempts := 0
			timeout := &flaps.FlapsError{ResponseStatusCode: 408, OriginalError: fmt.Errorf("upstream timeout")}
			client := &mock.FlapsClient{
				LaunchFunc: func(_ context.Context, _ string, input fly.LaunchMachineInput) (*fly.Machine, error) {
					calls = append(calls, "launch")
					require.True(t, input.SkipLaunch)
					require.True(t, input.SkipServiceRegistration)
					require.Positive(t, input.LeaseTTL)
					require.Empty(t, input.Config.Schedule)
					if tc.fault == "compose" {
						require.Empty(t, input.ImagePins)
						require.Equal(t, "attempt", input.Config.Metadata[composeReplacementReleaseKey])
						require.NotContains(t, desired.Config.Metadata, composeReplacementReleaseKey)
					} else {
						require.Equal(t, &map[string]string{"new": digest}, input.ImagePins)
						require.NotContains(t, input.Config.Metadata, composeReplacementReleaseKey)
					}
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
					for _, sibling := range oldState.Machines[1:] {
						current := *sibling
						current.LeaseNonce = ""
						live = append(live, &current)
					}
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
				FindLeaseFunc: func(_ context.Context, _, id string) (*fly.MachineLease, error) {
					if originalDeleted && id == t.Name()+"-b" {
						recoveryChecks++
						if recoveryChecks == 1 || tc.fault == "exhausted" {
							return nil, &flaps.FlapsError{ResponseStatusCode: 429, OriginalError: fmt.Errorf("rate limited")}
						}
					}

					return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: id, Version: "v1"}}, nil
				},
				AcquireLeaseFunc: func(_ context.Context, _, id string, _ *int) (*fly.MachineLease, error) {
					if throttle && id != "replacement" {
						return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: id, Version: "v1"}}, nil
					}
					if retryLease && id == original.ID {
						originalLeases++
						if originalLeases == 1 || originalDeleted {
							return nil, &flaps.FlapsError{ResponseStatusCode: 404, OriginalError: fmt.Errorf("machine not found")}
						}

						return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: "original-lease"}}, nil
					}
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
					if throttle && id != "replacement" {
						require.Equal(t, id, nonce)

						return nil
					}
					if retryLease && id == original.ID {
						require.Equal(t, "original-lease", nonce)

						return nil
					}
					require.Equal(t, "replacement", id)
					require.NotEmpty(t, nonce)

					return nil
				},
				WaitFunc: func(_ context.Context, _, id string, _ ...flaps.WaitOption) error {
					calls = append(calls, "wait")
					require.Equal(t, "replacement", id)
					return nil
				},
				DestroyFunc: func(_ context.Context, _ string, input fly.RemoveMachineInput, nonce string) error {
					calls = append(calls, "destroy")
					deleteAttempts++
					require.Equal(t, original.ID, input.ID)
					require.True(t, input.Kill)
					if retryLease {
						require.Equal(t, "original-lease", nonce)
					} else {
						require.Empty(t, nonce)
					}
					if tc.fault == "delete-denied" {
						return timeout
					}
					if (tc.fault == "destroy" || tc.fault == "rolling-destroy") && deleteAttempts <= 2 {
						originalDeleted = true
						return timeout
					}
					if originalDeleted {
						return nil // flyd acknowledges a repeated DELETE of a destroyed Machine.
					}
					if deleteAttempts == 1 {
						switch tc.fault {
						case "timeout-missing":
							return timeout
						case "gateway-missing":
							return &flaps.FlapsError{ResponseStatusCode: 502, OriginalError: fmt.Errorf("bad gateway")}
						}
					}
					if tc.fault == "missing" || tc.fault == "timeout-missing" || tc.fault == "gateway-missing" {
						return &flaps.FlapsError{ResponseStatusCode: 404, OriginalError: fmt.Errorf("already deleted")}
					}
					originalDeleted = true
					if tc.fault == "eof" {
						return fmt.Errorf("lost DELETE reply: %w", io.ErrUnexpectedEOF)
					}

					return nil
				},
				UpdateFunc: func(_ context.Context, _ string, input fly.LaunchMachineInput, nonce string) (*fly.Machine, error) {
					calls = append(calls, "restore")
					require.Equal(t, &map[string]string{"new": digest}, input.ImagePins)
					require.True(t, originalDeleted)
					require.True(t, input.SkipLaunch)
					require.Equal(t, "replacement", input.ID)
					require.Equal(t, "hourly", input.Config.Schedule)
					require.NotEmpty(t, nonce)
					replacement.Config = input.Config

					return replacement, nil
				},
				StartFunc: func(_ context.Context, _, id, nonce string) (*fly.MachineStartResponse, error) {
					calls = append(calls, "start")
					require.Equal(t, "replacement", id)
					require.NotEmpty(t, nonce)
					require.True(t, originalDeleted)
					require.True(t, replacement.Cordoned)
					if throttle && recoveryChecks == 0 {
						return nil, timeout
					}
					replacement.State = "started"

					return &fly.MachineStartResponse{}, nil
				},
				UncordonFunc: func(_ context.Context, _, id, nonce string) error {
					calls = append(calls, "uncordon")
					require.Equal(t, "replacement", id)
					require.NotEmpty(t, nonce)
					require.True(t, originalDeleted)
					if (tc.fault == "uncordon" || retryLease) && !failedUncordon {
						failedUncordon = true
						return timeout
					}
					replacement.Cordoned = false

					return nil
				},
			}
			ctx = flapsutil.NewContextWithClient(ctx, client)
			md := &machineDeployment{
				flapsClient: client, io: iostreams.FromContext(ctx), app: &flaps.App{Name: "test"},
				appConfig: &appconfig.Config{AppName: "test"}, img: "new", maxUnavailable: 1,
				imgPin:      "new@" + digest,
				waitTimeout: time.Second, leaseTimeout: time.Minute,
			}
			if tc.fault == "compose" {
				md.releaseId = "attempt"
				md.composeProjectImage = new(false)
			}
			if retryLease || throttle {
				md.deployRetries = 1
				md.deployRetryBackoff = func(int) time.Duration { return 0 }
				md.leaseDelayBetween = deploymentLeaseRefreshDelay(md.leaseTimeout)
			}
			if tc.fault == "rolling-destroy" || throttle {
				md.strategy = "rolling"
			} else if tc.fault == "destroy" || tc.fault == "uncordon" || retryLease {
				md.strategy = "canary"
			}
			err := md.updateMachinesWRecovery(ctx, oldState, oldState, newState, nil, updateMachineSettings{
				pushForward: tc.fault != "deny" && tc.fault != "delete-denied" && tc.fault != "eof", skipHealthChecks: true, skipSmokeChecks: true,
			})
			switch tc.fault {
			case "deny":
				require.ErrorContains(t, err, "Sydney admission denied")
				require.False(t, originalDeleted)
				require.Nil(t, replacement)
			case "missing", "timeout-missing", "gateway-missing":
				require.ErrorIs(t, err, flaps.ErrFlapsNotFound)
				require.True(t, replacement.Cordoned)
				require.Equal(t, "stopped", replacement.State)
			case "exhausted":
				require.Error(t, err)
				require.True(t, originalDeleted)
				require.True(t, replacement.Cordoned)
				require.Equal(t, "stopped", replacement.State)
			case "delete-denied":
				require.ErrorContains(t, err, "destroying original Machine")
				require.False(t, originalDeleted)
				require.True(t, replacement.Cordoned)
				require.Equal(t, "stopped", replacement.State)
			default:
				require.NoError(t, err)
				require.True(t, originalDeleted)
				require.False(t, replacement.Cordoned)
				require.Equal(t, tc.state, replacement.State)
			}
			if retryLease {
				require.Equal(t, 2, originalLeases)
			}
			if tc.fault == "launch" {
				require.Equal(t, 2, leaseRecoveries)
			}
			if throttle {
				require.Equal(t, 2, recoveryChecks)
			}
			require.Equal(t, tc.want, calls)
		})
	}
}

func TestReplacementWithHeldLease(t *testing.T) {
	for _, tc := range []struct {
		name string
		spot *fly.MachineSpot
		want []string
	}{
		{"cancel during delete", nil, []string{"launch", "destroy", "start", "uncordon"}},
		{"spot", &fly.MachineSpot{MaxPriceFraction: 0.5}, []string{"destroy", "launch"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(withQuietIOStreams(t.Context()))
			defer cancel()
			var calls []string
			client := &mock.FlapsClient{
				GetRegionsFunc: func(context.Context) (*flaps.RegionData, error) {
					require.NotNil(t, tc.spot)
					return deprecatedRegions, nil
				},
				AcquireLeaseFunc: func(context.Context, string, string, *int) (*fly.MachineLease, error) {
					return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: "held"}}, nil
				},
				ReleaseLeaseFunc: func(context.Context, string, string, string) error { return nil },
				LaunchFunc: func(_ context.Context, _ string, input fly.LaunchMachineInput) (*fly.Machine, error) {
					calls = append(calls, "launch")
					require.Equal(t, tc.spot == nil, input.SkipLaunch)

					return &fly.Machine{ID: "new", Config: input.Config, LeaseNonce: "new-lease"}, nil
				},
				WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error { return nil },
				DestroyFunc: func(call context.Context, _ string, input fly.RemoveMachineInput, nonce string) error {
					calls = append(calls, "destroy")
					require.Equal(t, "old", input.ID)
					require.Equal(t, "held", nonce)
					if tc.spot == nil {
						cancel()
					}

					return call.Err()
				},
				StartFunc: func(call context.Context, _, id, _ string) (*fly.MachineStartResponse, error) {
					calls = append(calls, "start")
					require.Equal(t, "new", id)
					_, bounded := call.Deadline()
					require.True(t, bounded)

					return &fly.MachineStartResponse{}, call.Err()
				},
				UncordonFunc: func(call context.Context, _, id, _ string) error {
					calls = append(calls, "uncordon")
					require.Equal(t, "new", id)

					return call.Err()
				},
			}
			md := &machineDeployment{flapsClient: client, io: iostreams.FromContext(ctx), app: &flaps.App{Name: "test"}, leaseTimeout: time.Minute}
			cfg := &fly.MachineConfig{Spot: tc.spot}
			lm := machine.NewLeasableMachine(client, md.io, "test", &fly.Machine{ID: "old", Region: "ord", Config: cfg, HostStatus: fly.HostStatusOk}, false)
			require.NoError(t, lm.AcquireLease(ctx, md.leaseTimeout))
			entry := &machineUpdateEntry{leasableMachine: lm, launchInput: &fly.LaunchMachineInput{Region: "ord", Config: cfg}}
			require.NoError(t, md.updateMachineByReplace(ctx, entry))
			require.Equal(t, tc.want, calls)
		})
	}
}
