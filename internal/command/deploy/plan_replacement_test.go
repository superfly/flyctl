package deploy

import (
	"context"
	"fmt"
	"slices"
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
			originalState := oldState
			if tc.createOnly {
				originalState = current
			}
			err := md.updateMachinesWRecovery(ctx, originalState, current, desired, nil, settings)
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
	err := md.updateMachinesWRecovery(ctx, &AppState{}, &AppState{}, desired, nil, updateMachineSettings{outerMachines: map[string]*fly.Machine{}, pushForward: true, skipHealthChecks: true, skipSmokeChecks: true})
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
		{"control denied", "started", "no-control", []string{"launch", "wait"}},
		{"admission denied", "started", "deny", []string{"launch"}},
		{"unreachable original", "started", "unreachable", nil},
		{"healthy leased source", "started", "", []string{"launch", "wait", "destroy", "start", "uncordon"}},
		{"preserve stopped", "stopped", "", []string{"launch", "wait", "destroy", "uncordon"}},
		{"launch response lost", "started", "launch", []string{"launch", "wait", "destroy", "start", "uncordon"}},
		{"deletion unconfirmed", "started", "delete-denied", []string{"launch", "wait", "destroy"}},
		{"original changed after lease release", "started", "source-changed", []string{"launch", "wait", "destroy"}},
		{"stage changed before first delete", "started", "stage-initial-changed", []string{"launch", "wait"}},
		{"stage changed after lease release", "started", "stage-changed", []string{"launch", "wait", "destroy"}},
		{"destroy response lost", "started", "destroy", []string{"launch", "wait", "destroy", "start", "uncordon"}},
		{"original missing after delete", "started", "missing-after-delete", []string{"launch", "wait", "destroy"}},
		{"lease elapsed before confirmation", "started", "lease-elapsed", []string{"launch", "wait", "destroy"}},
		{"original still destroying", "started", "still-destroying", []string{"launch", "wait", "destroy"}},
		{"wrong original version", "started", "changed-version", []string{"launch", "wait", "destroy"}},
		{"foreign tombstone", "started", "tombstone", []string{"launch", "wait", "destroy"}},
		{"restore schedule", "stopped", "schedule", []string{"launch", "wait", "destroy", "restore", "wait", "uncordon"}},
		{"lost start response", "started", "lost-start", []string{"launch", "wait", "destroy", "start", "uncordon"}},
		{"lost start after exit", "started", "lost-start-exit", []string{"launch", "wait", "destroy", "start"}},
		{"activation retry", "started", "uncordon", []string{"launch", "wait", "destroy", "start", "uncordon", "uncordon"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := withQuietIOStreams(t.Context())
			original := &fly.Machine{
				ID: t.Name(), Region: "syd", State: tc.state, HostStatus: fly.HostStatusOk, InstanceID: "source-v1",
				Config: &fly.MachineConfig{Image: "old"},
			}
			t.Cleanup(func() { healthChecksPassed.Delete(original.ID) })
			if tc.fault == "unreachable" {
				original.HostStatus = fly.HostStatusUnreachable
				original.IncompleteConfig = original.Config
				original.Config = nil
			}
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
					require.Equal(t, original.ID, input.Config.Metadata[replacementOriginalKey])
					require.NotContains(t, desired.Config.Metadata, replacementOriginalKey)
					require.Positive(t, input.LeaseTTL)
					require.Empty(t, input.Config.Schedule)
					require.False(t, originalDeleted)
					if tc.fault == "deny" {
						return nil, &flaps.FlapsError{ResponseStatusCode: 403, OriginalError: fmt.Errorf("Sydney admission denied")}
					}
					replacement = &fly.Machine{ID: "replacement", InstanceID: "staged-version", HostStatus: fly.HostStatusOk, State: "stopped", Config: input.Config, LeaseNonce: "launch-lease", Cordoned: true}
					if tc.fault == "launch" {
						return nil, timeout
					}

					return replacement, nil
				},
				GetFunc: func(ctx context.Context, _ string, id string) (*fly.Machine, error) {
					if id == original.ID {
						fresh := *original
						if tc.fault == "source-changed" && slices.Contains(calls, "destroy") {
							fresh.InstanceID = "new-original"
						}
						if originalDeleted {
							fresh.State = fly.MachineStateDestroyed
						}
						if originalDeleted && tc.fault == "lease-elapsed" {
							_, bounded := ctx.Deadline()
							require.True(t, bounded)
							<-ctx.Done()
						}
						if originalDeleted && tc.fault == "missing-after-delete" {
							return nil, &flaps.FlapsError{ResponseStatusCode: 404, OriginalError: fmt.Errorf("missing")}
						}
						if originalDeleted && tc.fault == "still-destroying" {
							fresh.State = fly.MachineStateDestroying
						}
						if originalDeleted && tc.fault == "changed-version" {
							fresh.InstanceID = "different"
						}
						if originalDeleted && tc.fault == "tombstone" {
							fresh.HostStatus = fly.HostStatusUnreachable
						}

						return &fresh, nil
					}
					require.Equal(t, replacement.ID, id)
					if tc.fault == "stage-initial-changed" || (tc.fault == "stage-changed" && slices.Contains(calls, "destroy")) {
						changed := *replacement
						changed.InstanceID = "updated-by-other-client"
						return &changed, nil
					}

					return replacement, nil
				},
				ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
					var live []*fly.Machine
					if !originalDeleted {
						copy := *original
						if tc.fault == "source-changed" && slices.Contains(calls, "destroy") {
							copy.InstanceID = "new-original"
						}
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
					if id == original.ID {
						return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: "source-lease"}}, nil
					}
					require.Equal(t, "replacement", id)
					return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: "recovery-lease"}}, nil
				},
				RefreshLeaseFunc: func(_ context.Context, _, id string, _ *int, nonce string) (*fly.MachineLease, error) {
					if id == original.ID {
						require.Equal(t, "source-lease", nonce)
						return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: nonce}}, nil
					}
					require.Equal(t, "replacement", id)
					if nonce != "" {
						return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: nonce}}, nil
					}
					leaseRecoveries++
					if leaseRecoveries == 1 {
						return nil, &flaps.FlapsError{ResponseStatusCode: 409, OriginalError: fmt.Errorf("lease currently held by launch")}
					}

					return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: "recovery-lease"}}, nil
				},
				ReleaseLeaseFunc: func(_ context.Context, _, id, nonce string) error {
					require.Contains(t, []string{original.ID, "replacement"}, id)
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
					require.Equal(t, original.ID, input.ID)
					require.True(t, input.Kill)
					require.Equal(t, "source-lease", nonce)
					if tc.fault == "delete-denied" || tc.fault == "stage-changed" || tc.fault == "source-changed" {
						return timeout
					}
					if originalDeleted {
						return &flaps.FlapsError{ResponseStatusCode: 404, OriginalError: fmt.Errorf("already deleted")}
					}
					originalDeleted = true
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
					require.Equal(t, original.ID, input.Config.Metadata[replacementOriginalKey])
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
					replacement.State = "started"
					if tc.fault == "lost-start" {
						return nil, timeout
					}
					if tc.fault == "lost-start-exit" {
						replacement.State = "stopped"
						return nil, timeout
					}

					return &fly.MachineStartResponse{}, nil
				},
				CordonFunc: func(_ context.Context, _ string, id, nonce string) error {
					require.Equal(t, replacement.ID, id)
					require.NotEmpty(t, nonce)
					if tc.fault == "no-control" {
						return &flaps.FlapsError{ResponseStatusCode: 403, OriginalError: fmt.Errorf("insufficient control permission")}
					}

					return nil
				},
				DeleteMetadataFunc: func(_ context.Context, _, id, key string) error {
					require.Equal(t, replacement.ID, id)
					require.Equal(t, replacementOriginalKey, key)
					require.False(t, replacement.Cordoned)
					delete(replacement.Config.Metadata, key)
					return nil
				},
				UncordonFunc: func(_ context.Context, _, id, nonce string) error {
					calls = append(calls, "uncordon")
					require.Equal(t, "replacement", id)
					require.NotEmpty(t, nonce)
					require.True(t, originalDeleted)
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
				flapsClient: client, io: iostreams.FromContext(ctx), app: &flaps.App{Name: "test"},
				appConfig: &appconfig.Config{AppName: "test"}, img: "new", maxUnavailable: 1,
				waitTimeout: time.Second, leaseTimeout: time.Minute,
			}
			if tc.fault == "lease-elapsed" {
				md.leaseTimeout = 2 * time.Second
			}
			err := md.updateMachinesWRecovery(ctx, oldState, oldState, newState, nil, updateMachineSettings{
				pushForward: tc.fault != "deny" && tc.fault != "no-control" && tc.fault != "delete-denied", skipHealthChecks: true, skipSmokeChecks: true,
			})
			switch tc.fault {
			case "unreachable":
				require.ErrorContains(t, err, "cannot confirm ownership")
				require.Nil(t, replacement)
				require.False(t, originalDeleted)
			case "deny":
				require.ErrorContains(t, err, "Sydney admission denied")
				require.False(t, originalDeleted)
				require.Nil(t, replacement)
			case "tombstone", "lease-elapsed", "missing-after-delete", "still-destroying", "changed-version":
				require.ErrorContains(t, err, "remains cordoned")
				require.True(t, originalDeleted)
				require.True(t, replacement.Cordoned)
			case "lost-start-exit":
				require.ErrorContains(t, err, "could not confirm start")
				require.True(t, replacement.Cordoned)
			case "no-control":
				require.ErrorContains(t, err, "insufficient control permission")
				require.False(t, originalDeleted)
				require.True(t, replacement.Cordoned)
			case "source-changed", "stage-changed", "stage-initial-changed":
				require.Error(t, err)
				require.False(t, originalDeleted)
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
			if tc.fault == "launch" {
				require.Equal(t, 2, leaseRecoveries)
			}
			require.Equal(t, tc.want, calls)
		})
	}
}

func TestReplacementUsesOriginalLeaseWithoutDeployRetries(t *testing.T) {
	ctx := withQuietIOStreams(t.Context())
	io := iostreams.FromContext(ctx)
	original := &fly.Machine{ID: "original", InstanceID: "source-v1", HostStatus: fly.HostStatusOk, State: "started", Config: &fly.MachineConfig{Image: "old", Metadata: map[string]string{}}}
	input := &fly.LaunchMachineInput{Config: &fly.MachineConfig{Image: "new"}, RequiresReplacement: true}
	var observed string
	var staged *fly.Machine
	client := &mock.FlapsClient{
		RefreshLeaseFunc: func(_ context.Context, _, _ string, _ *int, n string) (*fly.MachineLease, error) {
			return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: n}}, nil
		},
		GetFunc: func(_ context.Context, _, id string) (*fly.Machine, error) {
			if id == "staged" {
				return staged, nil
			}
			fresh := *original
			if observed != "" {
				fresh.State = fly.MachineStateDestroyed
			}

			return &fresh, nil
		},
		AcquireLeaseFunc: func(context.Context, string, string, *int) (*fly.MachineLease, error) {
			return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: "original-owned"}}, nil
		},
		LaunchFunc: func(_ context.Context, _ string, in fly.LaunchMachineInput) (*fly.Machine, error) {
			staged = &fly.Machine{ID: "staged", InstanceID: "staged-v1", HostStatus: fly.HostStatusOk, Config: in.Config, LeaseNonce: "new-owned", State: "stopped", Cordoned: true}
			return staged, nil
		},
		WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error { return nil },
		DestroyFunc: func(_ context.Context, _ string, _ fly.RemoveMachineInput, nonce string) error {
			observed = nonce
			if nonce != "original-owned" {
				return fmt.Errorf("lease mismatch")
			}
			return nil
		},
		StartFunc: func(context.Context, string, string, string) (*fly.MachineStartResponse, error) {
			return &fly.MachineStartResponse{}, nil
		},
		CordonFunc:         func(context.Context, string, string, string) error { return nil },
		DeleteMetadataFunc: func(context.Context, string, string, string) error { return nil },
		UncordonFunc:       func(context.Context, string, string, string) error { return nil },
		ReleaseLeaseFunc:   func(context.Context, string, string, string) error { return nil },
	}
	set := machine.NewMachineSet(client, io, "test", []*fly.Machine{original}, false)
	md := &machineDeployment{machineSet: set, io: io, colorize: io.ColorScheme(), flapsClient: client, app: &flaps.App{Name: "test"}, strategy: "rolling", maxUnavailable: 1, waitTimeout: time.Second, leaseTimeout: time.Minute, leaseDelayBetween: time.Hour}
	ctx = flapsutil.NewContextWithClient(ctx, client)
	require.NoError(t, set.AcquireLeases(ctx, time.Minute))
	defer set.ReleaseLeases(ctx)
	require.NoError(t, md.updateMachineByReplace(ctx, &machineUpdateEntry{leasableMachine: set.GetMachines()[0], launchInput: input}))
	require.NotNil(t, staged)
	require.Equal(t, "original-owned", observed)
}

func TestFreshDeployWithStagedReplacement(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		includeOriginal, cordoned bool
		only                      string
		blocked                   bool
	}{
		{"both Machines", true, true, "", true},
		{"only original selected", true, true, "original", true},
		{"after original deleted", false, true, "", true},
		{"unrelated selection", true, true, "other", false},
		{"already activated", false, false, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			staged := testFlyLaunchMachine("replacement")
			staged.HostStatus = fly.HostStatusOk
			staged.Cordoned = tc.cordoned
			staged.Config.Metadata[replacementOriginalKey] = "original"
			live := []*fly.Machine{staged, testFlyLaunchMachine("other")}
			if tc.includeOriginal {
				live = append(live, testFlyLaunchMachine("original"))
			}
			md := testMachineDeploymentForSetMachines(t, "rolling", live, live)
			if tc.only != "" {
				md.onlyMachines = map[string]bool{tc.only: true}
			}
			err := md.setMachinesForDeployment(t.Context())
			if tc.blocked {
				require.ErrorContains(t, err, "replacement is staged to replace original")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestReplacementOfSpotMachineKeepsOriginal(t *testing.T) {
	ctx := withQuietIOStreams(t.Context())
	io := iostreams.FromContext(ctx)
	client := &mock.FlapsClient{}
	md := &machineDeployment{io: io, flapsClient: client, app: &flaps.App{Name: "app"}}
	cfg := &fly.MachineConfig{Spot: &fly.MachineSpot{MaxPriceFraction: 0.5}}
	original := &fly.Machine{ID: "original", Config: cfg}
	entry := &machineUpdateEntry{leasableMachine: machine.NewLeasableMachine(client, io, "app", original, false), launchInput: &fly.LaunchMachineInput{Config: cfg}}
	require.ErrorContains(t, md.updateMachineByReplace(ctx, entry), "original has been kept")
}

// Both deploys planned from the same live original. Its host can come back
// with that instance still alive after Flaps acknowledged a foreign tombstone.
func TestOverlappingReplacementsRequireSourceHostDeletion(t *testing.T) {
	ctx := withQuietIOStreams(t.Context())
	io := iostreams.FromContext(ctx)
	source := fly.Machine{ID: "original", InstanceID: "original-v1", State: "started", HostStatus: fly.HostStatusOk, Config: &fly.MachineConfig{Image: "old"}}
	deleted := false
	var started, uncordoned []string
	deletes := 0
	attempt := func(id string, hostConfirms bool) error {
		// Model the original lease passing to the second deploy after the first exits.
		original := source
		original.LeaseNonce = "original-lease-" + id
		var staged *fly.Machine
		client := &mock.FlapsClient{
			LaunchFunc: func(_ context.Context, _ string, in fly.LaunchMachineInput) (*fly.Machine, error) {
				staged = &fly.Machine{ID: id, InstanceID: id + "-v1", State: "stopped", Cordoned: true, HostStatus: fly.HostStatusOk, LeaseNonce: "new-" + id, Config: in.Config}
				return staged, nil
			},
			RefreshLeaseFunc: func(_ context.Context, _, machineID string, _ *int, nonce string) (*fly.MachineLease, error) {
				if machineID == id {
					require.Equal(t, "new-"+id, nonce)
				} else {
					require.Equal(t, source.ID, machineID)
					require.Equal(t, original.LeaseNonce, nonce)
				}

				return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: nonce}}, nil
			},
			GetFunc: func(_ context.Context, _, machineID string) (*fly.Machine, error) {
				if machineID == id {
					return staged, nil
				}
				require.Equal(t, source.ID, machineID)
				current := source
				if deleted {
					current.State = fly.MachineStateDestroyed
				}

				return &current, nil
			},
			WaitFunc:   func(context.Context, string, string, ...flaps.WaitOption) error { return nil },
			CordonFunc: func(context.Context, string, string, string) error { return nil },
			DestroyFunc: func(_ context.Context, _ string, in fly.RemoveMachineInput, nonce string) error {
				require.Equal(t, source.ID, in.ID)
				require.Equal(t, original.LeaseNonce, nonce)
				deletes++
				deleted = hostConfirms
				return nil
			},
			StartFunc: func(_ context.Context, _, machineID, _ string) (*fly.MachineStartResponse, error) {
				started = append(started, machineID)
				return &fly.MachineStartResponse{}, nil
			},
			UncordonFunc: func(_ context.Context, _, machineID, _ string) error {
				uncordoned = append(uncordoned, machineID)
				return nil
			},
			ReleaseLeaseFunc:   func(context.Context, string, string, string) error { return nil },
			DeleteMetadataFunc: func(context.Context, string, string, string) error { return nil },
		}
		md := &machineDeployment{io: io, app: &flaps.App{Name: "test"}, flapsClient: client, waitTimeout: time.Second, leaseTimeout: time.Minute}
		lm := machine.NewLeasableMachine(client, io, "test", &original, false)
		_, err := md.replaceMachineCreateFirst(ctx, original.ID, lm, fly.LaunchMachineInput{Config: &fly.MachineConfig{Image: "new"}})

		return err
	}

	require.ErrorContains(t, attempt("first", false), "could not confirm original Machine")
	require.NoError(t, attempt("second", true))
	require.Equal(t, 2, deletes, "both Flaps deletes succeeded")
	require.Equal(t, []string{"second"}, started)
	require.Equal(t, started, uncordoned)
}
