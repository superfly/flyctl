package deploy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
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
	"github.com/superfly/flyctl/internal/requestauth/authtest"
	"github.com/superfly/flyctl/internal/statuslogger"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/iostreams"
)

func TestUpdateExistingMachinesWRecovery(t *testing.T) {
	ios, _, _, _ := iostreams.Test()
	client := &mockFlapsClient{}
	client.machines = []*fly.Machine{{ID: "test-machine-id", LeaseNonce: "foobar"}}
	md := &machineDeployment{
		app:         &flaps.App{},
		io:          ios,
		colorize:    ios.ColorScheme(),
		flapsClient: client,
		strategy:    "canary",
	}

	ctx := context.Background()
	err := md.updateExistingMachinesWRecovery(ctx, nil)
	assert.NoError(t, err)

	err = md.updateExistingMachinesWRecovery(ctx, []*machineUpdateEntry{
		{
			leasableMachine: machine.NewLeasableMachine(client, ios, "", &fly.Machine{}, false),
			launchInput:     &fly.LaunchMachineInput{},
		},
	})
	assert.Error(t, err, "failed to find machine test-machine-id")
}

type disappearingBlueMachineClient struct {
	*mockFlapsClient
	missingIDs    map[string]bool
	removeMissing bool
	leaseErrors   map[string]error
	mu            sync.Mutex
	leaseHits     map[string]int
	cordons       []string
	stops         []string
	tags          []string
}

func (c *disappearingBlueMachineClient) AcquireLease(ctx context.Context, appName, machineID string, ttl *int) (*fly.MachineLease, error) {
	c.mu.Lock()
	c.leaseHits[machineID]++
	firstMissingLease := c.missingIDs[machineID] && c.leaseHits[machineID] == 1
	c.mu.Unlock()

	if err := c.leaseErrors[machineID]; err != nil {
		return nil, err
	}

	if firstMissingLease && c.removeMissing {
		c.mockFlapsClient.mu.Lock()
		c.machines = lo.Reject(c.machines, func(m *fly.Machine, _ int) bool { return m.ID == machineID })
		c.mockFlapsClient.mu.Unlock()
	}

	if firstMissingLease {
		return nil, &flaps.FlapsError{
			OriginalError:      errors.New("machine not found"),
			ResponseStatusCode: http.StatusNotFound,
			ResponseBody:       []byte("machine not found"),
		}
	}

	return c.mockFlapsClient.AcquireLease(ctx, appName, machineID, ttl)
}

func (c *disappearingBlueMachineClient) Cordon(ctx context.Context, appName, machineID, nonce string) error {
	c.mu.Lock()
	c.cordons = append(c.cordons, machineID)
	c.mu.Unlock()

	return c.mockFlapsClient.Cordon(ctx, appName, machineID, nonce)
}

func (c *disappearingBlueMachineClient) Stop(ctx context.Context, appName string, in fly.StopMachineInput, nonce string) error {
	c.mu.Lock()
	c.stops = append(c.stops, in.ID)
	c.mu.Unlock()

	return c.mockFlapsClient.Stop(ctx, appName, in, nonce)
}

func (c *disappearingBlueMachineClient) SetMetadata(ctx context.Context, appName, machineID, key, value string) error {
	c.mu.Lock()
	c.tags = append(c.tags, machineID)
	c.mu.Unlock()

	return c.mockFlapsClient.SetMetadata(ctx, appName, machineID, key, value)
}

func TestBlueGreenDeployRecoversWhenLeaseTargetWasDeleted(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		oldCount     int
		missing      map[string]bool
		marked       map[string]bool
		oldUntagged  string
		differentOld string
		cordoned     string
		wantErr      error
		wantLaunches int
		wantLive     []string
	}{
		{name: "one of two", oldCount: 2, missing: map[string]bool{"blue-2": true}, wantLaunches: 2, wantLive: []string{"blue-1"}},
		{name: "all targets", oldCount: 2, missing: map[string]bool{"blue-1": true, "blue-2": true}, wantLaunches: 2},
		{name: "sole target", oldCount: 1, missing: map[string]bool{"blue-1": true}, wantLaunches: 1},
		{name: "last marked old target", oldCount: 2, missing: map[string]bool{"blue-2": true}, marked: map[string]bool{"blue-2": true}, wantLaunches: 1, wantLive: []string{"blue-1"}},
		{name: "resumed cleanup and missing old target", oldCount: 3, missing: map[string]bool{"blue-3": true}, marked: map[string]bool{"blue-2": true, "blue-3": true}, wantLaunches: 1, wantLive: []string{"blue-2", "blue-1"}},
		{name: "marked sole target still needed", oldCount: 1, missing: map[string]bool{"blue-1": true}, marked: map[string]bool{"blue-1": true}, wantLaunches: 1},
		{name: "vanished unmarked old target", oldCount: 3, missing: map[string]bool{"blue-3": true}, marked: map[string]bool{"blue-2": true}, oldUntagged: "blue-3", wantErr: ErrMultipleImageVersions},
		{name: "all old targets vanished with partial mark", oldCount: 3, missing: map[string]bool{"blue-2": true, "blue-3": true}, marked: map[string]bool{"blue-2": true}, oldUntagged: "blue-3", wantErr: ErrMultipleImageVersions},
		{name: "marked old vanished with cordoned survivor", oldCount: 2, missing: map[string]bool{"blue-2": true}, marked: map[string]bool{"blue-2": true}, cordoned: "blue-1", wantErr: ErrMultipleImageVersions},
		{name: "distinct last survivor vanished", oldCount: 2, missing: map[string]bool{"blue-1": true}, marked: map[string]bool{"blue-2": true}, wantErr: ErrMultipleImageVersions},
		{name: "vanished marked targets ran different images", oldCount: 3, missing: map[string]bool{"blue-2": true, "blue-3": true}, marked: map[string]bool{"blue-2": true, "blue-3": true}, differentOld: "blue-3", wantErr: ErrMultipleImageVersions},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var machines []*fly.Machine
			for i := 1; i <= scenario.oldCount; i++ {
				id := fmt.Sprintf("blue-%d", i)
				m := &fly.Machine{
					ID: id, HostStatus: fly.HostStatusOk, Cordoned: scenario.cordoned == id,
					ImageRef: fly.MachineImageRef{Repository: "test-app", Tag: "current"},
					Config:   &fly.MachineConfig{Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "app"}},
				}
				if scenario.marked[id] || scenario.oldUntagged == id {
					m.ImageRef.Tag = "old"
				}
				if scenario.differentOld == id {
					m.ImageRef.Tag = "other-old"
				}
				if scenario.marked[id] {
					m.Config.Metadata[fly.MachineConfigMetadataKeyFlyctlBGTag] = safeToDestroyValue
				}
				machines = append(machines, m)
			}
			client := &disappearingBlueMachineClient{
				mockFlapsClient: &mockFlapsClient{machines: machines},
				missingIDs:      scenario.missing,
				removeMissing:   true,
				leaseHits:       map[string]int{},
			}
			client.GetFunc = func(ctx context.Context, app, id string) (*fly.Machine, error) {
				for _, m := range machines {
					if id == m.ID {
						return m, nil
					}
				}

				return &fly.Machine{ID: id, Checks: []*fly.MachineCheckStatus{{Name: "check", Status: fly.Passing}}}, nil
			}
			md, entries := blueGreenLeaseDeployment(client, machines)
			ctx := flapsutil.NewContextWithClient(t.Context(), client)
			if scenario.name == "one of two" {
				require.NoError(t, md.updateExistingMachines(ctx, entries))
			} else {
				blue, err := md.acquireBlueGreenLeases(ctx, entries)
				require.NoError(t, err)
				defer md.machineSet.ReleaseLeases(ctx)
				bg := BlueGreenStrategy(md, blue)
				bg.greenMachineBlueprints = entries
				bg.waitBeforeCordon = 0
				bg.waitBeforeStop = 0
				require.ErrorIs(t, bg.Deploy(ctx), scenario.wantErr)
			}

			require.Len(t, client.launchInputs, scenario.wantLaunches)
			require.Len(t, client.destroyCalls, len(scenario.wantLive))
			for i, id := range scenario.wantLive {
				require.Equal(t, id, client.destroyCalls[i].input.ID)
				require.Equal(t, fmt.Sprintf("%x-lease", id), client.destroyCalls[i].nonce)
			}
			for id := range scenario.missing {
				require.Equal(t, 1, client.leaseHits[id], "do not reacquire a confirmed-missing Machine")
			}
			require.Equal(t, scenario.wantLive, client.cordons)
			require.Equal(t, scenario.wantLive, client.stops)
			for _, id := range client.tags {
				require.NotContains(t, scenario.missing, id)
			}
		})
	}
}

func blueGreenLeaseDeployment(client flapsutil.FlapsClient, machines []*fly.Machine) (*machineDeployment, machineUpdateEntries) {
	ios, _, _, _ := iostreams.Test()
	md := &machineDeployment{
		app:                &flaps.App{Name: "test-app"},
		appConfig:          &appconfig.Config{AppName: "test-app"},
		io:                 ios,
		colorize:           ios.ColorScheme(),
		flapsClient:        client,
		machineSet:         machine.NewMachineSet(client, ios, "test-app", machines, false),
		leaseTimeout:       time.Minute,
		leaseDelayBetween:  time.Hour,
		waitTimeout:        time.Second,
		maxConcurrent:      2,
		strategy:           "bluegreen",
		deployRetryBackoff: func(int) time.Duration { return 0 },
	}
	entries := lo.Map(md.machineSet.GetMachines(), func(lm machine.LeasableMachine, _ int) *machineUpdateEntry {
		return &machineUpdateEntry{
			leasableMachine: lm,
			launchInput: &fly.LaunchMachineInput{
				ID: lm.Machine().ID,
				Config: &fly.MachineConfig{
					Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "app"},
					Checks:   map[string]fly.MachineCheck{"check": {}},
				},
			},
		}
	})

	return md, entries
}

func TestAcquireBlueGreenLeasesRetriesWhenMissingTargetIsStillListed(t *testing.T) {
	for _, retries := range []int{0, 1} {
		t.Run(fmt.Sprintf("retries=%d", retries), func(t *testing.T) {
			machines := []*fly.Machine{{ID: "blue-1"}}
			client := &disappearingBlueMachineClient{
				mockFlapsClient: &mockFlapsClient{machines: machines},
				missingIDs:      map[string]bool{"blue-1": true},
				leaseHits:       map[string]int{},
			}
			md, entries := blueGreenLeaseDeployment(client, machines)
			md.deployRetries = retries
			blue, err := md.acquireBlueGreenLeases(t.Context(), entries)
			if retries == 0 {
				require.Error(t, err)
				require.True(t, isMissingLeaseTarget(err))
				require.Empty(t, blue)
			} else {
				require.NoError(t, err)
				require.Equal(t, entries, blue)
			}
			require.Len(t, md.machineSet.GetMachines(), 1)
			require.Equal(t, 1+retries, client.leaseHits["blue-1"])
			require.NoError(t, md.machineSet.ReleaseLeases(t.Context()))
		})
	}
}

func TestAcquireBlueGreenLeasesDoesNotBypassSiblingFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "conflict", err: &flaps.FlapsError{OriginalError: errors.New("lease held by another deploy"), ResponseStatusCode: http.StatusConflict}},
		{name: "unrelated", err: errors.New("transport failed")},
		{name: "canceled", err: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			machines := []*fly.Machine{{ID: "missing"}, {ID: "blocked"}, {ID: "leased"}}
			client := &disappearingBlueMachineClient{
				mockFlapsClient: &mockFlapsClient{machines: machines},
				missingIDs:      map[string]bool{"missing": true},
				removeMissing:   true,
				leaseErrors:     map[string]error{"blocked": tc.err},
				leaseHits:       map[string]int{},
			}
			md, entries := blueGreenLeaseDeployment(client, machines)
			md.deployRetries = 3
			_, err := md.acquireBlueGreenLeases(t.Context(), entries)
			require.ErrorIs(t, err, tc.err)
			require.Len(t, md.machineSet.GetMachines(), 3)
			require.Empty(t, client.leases)
			require.Equal(t, 1, client.leaseHits["blocked"])
		})
	}
}

func TestAcquireBlueGreenLeasesOnlyRemovesExactMisses(t *testing.T) {
	planned := []*fly.Machine{{ID: "missing"}, {ID: "omitted"}}
	client := &disappearingBlueMachineClient{
		mockFlapsClient: &mockFlapsClient{},
		missingIDs:      map[string]bool{"missing": true},
		leaseHits:       map[string]int{},
	}
	md, entries := blueGreenLeaseDeployment(client, planned)
	blue, err := md.acquireBlueGreenLeases(t.Context(), entries)
	require.NoError(t, err)
	require.Equal(t, entries[1:], blue)
	require.True(t, blue[0].leasableMachine.HasLease())
	require.Equal(t, 2, client.leaseHits["omitted"])
	require.NoError(t, md.machineSet.ReleaseLeases(t.Context()))
	require.Empty(t, client.leases)
}

func TestAcquireBlueGreenLeasesDoesNotRetryListedTargetForFree(t *testing.T) {
	planned := []*fly.Machine{{ID: "absent"}, {ID: "listed"}}
	client := &disappearingBlueMachineClient{
		mockFlapsClient: &mockFlapsClient{machines: planned[1:]},
		missingIDs:      map[string]bool{"absent": true, "listed": true},
		leaseHits:       map[string]int{},
	}
	md, entries := blueGreenLeaseDeployment(client, planned)
	_, err := md.acquireBlueGreenLeases(t.Context(), entries)
	require.True(t, isMissingLeaseTarget(err))
	require.Equal(t, map[string]int{"absent": 1, "listed": 1}, client.leaseHits)
}

func TestAcquireBlueGreenLeasesRejectsChangedPlan(t *testing.T) {
	managedConfig := &fly.MachineConfig{Metadata: map[string]string{
		fly.MachineConfigMetadataKeyFlyPlatformVersion: fly.MachineFlyPlatformVersion2,
		fly.MachineConfigMetadataKeyFlyProcessGroup:    "app",
	}}
	planned := []*fly.Machine{{ID: "absent", Config: managedConfig}}
	client := &disappearingBlueMachineClient{
		mockFlapsClient: &mockFlapsClient{machines: []*fly.Machine{{ID: "replacement", Config: managedConfig}}},
		missingIDs:      map[string]bool{"absent": true},
		leaseHits:       map[string]int{},
	}
	md, entries := blueGreenLeaseDeployment(client, planned)
	ctx := flapsutil.NewContextWithClient(t.Context(), client)
	require.ErrorContains(t, md.updateExistingMachines(ctx, entries), "found unplanned Machine replacement")
	require.Empty(t, client.launchInputs)
	require.Empty(t, client.destroyCalls)
}

// TestUpdateMachineInPlaceRetriesTransientFailures guards the retry loop
// wrapped around leasableMachine.Update. flaps.Update is nonce-scoped and
// therefore idempotent under retry, so a transient 408 (upstream
// context.DeadlineExceeded) that used to abort the whole rolling deploy
// mid-stream must now be transparently retried until the update lands.
func TestUpdateMachineInPlaceRetriesTransientFailures(t *testing.T) {
	t.Run("succeeds after transient 408s", func(t *testing.T) {
		ios, _, _, _ := iostreams.Test()
		client := &mockFlapsClient{updateTransientFailures: 2}
		md := &machineDeployment{
			app:         &flaps.App{Name: "test-app"},
			io:          ios,
			colorize:    ios.ColorScheme(),
			flapsClient: client,
		}

		// A lease must be held to call Update. Mirror what the deploy pipeline
		// does: pre-populate LeaseNonce so leasableMachine reports HasLease.
		lm := machine.NewLeasableMachine(client, ios, "test-app", &fly.Machine{ID: "m1", LeaseNonce: "m1-nonce"}, false)
		entry := &machineUpdateEntry{
			leasableMachine: lm,
			launchInput:     &fly.LaunchMachineInput{ID: "m1", Config: &fly.MachineConfig{}},
		}

		ctx := context.Background()
		err := md.updateMachineInPlace(ctx, entry)
		assert.NoError(t, err, "transient 408s must be retried until Update lands")

		client.mu.Lock()
		calls := client.updateCalls
		remaining := client.updateTransientFailures
		client.mu.Unlock()

		assert.Equal(t, 0, remaining, "all transient failures should be consumed by retries")
		assert.Equal(t, 3, calls, "expected 2 failed attempts + 1 successful attempt")
	})

	t.Run("gives up on non-transient errors after one attempt", func(t *testing.T) {
		ios, _, _, _ := iostreams.Test()
		// updateTransientFailures counter isn't set — the *first* call will
		// return the mock's baseline error. We want to observe that the
		// retry loop doesn't hammer flaps on non-408 errors.
		client := &mockFlapsClient{}
		// Force a permanent non-transient error via a wrapper.
		client.updateTransientFailures = 0
		md := &machineDeployment{
			app:         &flaps.App{Name: "test-app"},
			io:          ios,
			colorize:    ios.ColorScheme(),
			flapsClient: &nonTransientUpdateClient{mockFlapsClient: client},
		}

		lm := machine.NewLeasableMachine(md.flapsClient, ios, "test-app", &fly.Machine{ID: "m1", LeaseNonce: "m1-nonce"}, false)
		entry := &machineUpdateEntry{
			leasableMachine: lm,
			launchInput:     &fly.LaunchMachineInput{ID: "m1", Config: &fly.MachineConfig{}},
		}

		err := md.updateMachineInPlace(context.Background(), entry)
		assert.Error(t, err, "non-transient errors must surface")

		client.mu.Lock()
		calls := client.updateCalls
		client.mu.Unlock()
		assert.Equal(t, 1, calls, "non-transient errors must fail on the first attempt — no wasted retries")
	})
}

// nonTransientUpdateClient overrides Update to return a 400 (definitely
// non-transient) so we can test the retry classifier's negative path
// without touching every field on mockFlapsClient.
type nonTransientUpdateClient struct {
	*mockFlapsClient
}

func (c *nonTransientUpdateClient) Update(ctx context.Context, appName string, builder fly.LaunchMachineInput, nonce string) (*fly.Machine, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.updateCalls++

	return nil, &flaps.FlapsError{
		OriginalError:      assertErr("bad request"),
		ResponseStatusCode: 400,
		ResponseBody:       []byte("bad request"),
	}
}

// assertErr is a tiny helper so we don't need to import errors just for a
// literal error in a test.
type assertErr string

func (e assertErr) Error() string { return string(e) }

func TestDeployMachinesApp(t *testing.T) {
	ios, _, _, _ := iostreams.Test()
	var checks atomic.Int32
	assertOrg := authtest.Organization(t, 7)
	client := &mockFlapsClient{checkRequest: func(ctx context.Context) { assertOrg(ctx); checks.Add(1) }}
	webClient := &mock.Client{
		GetAppLogsFunc: func(ctx context.Context, appName, token, region, instanceID string) (entries []fly.LogEntry, nextToken string, err error) {
			return nil, "", nil
		},
	}
	client.machines = []*fly.Machine{
		{ID: "m1", LeaseNonce: "m1-lease", Config: &fly.MachineConfig{Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "app"}}},
		{ID: "m2", LeaseNonce: "m2-lease", Config: &fly.MachineConfig{Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "app"}}},
		{ID: "m3", LeaseNonce: "m3-lease", Config: &fly.MachineConfig{Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "app"}}},
		{ID: "m4", LeaseNonce: "m4-lease", Config: &fly.MachineConfig{Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "app"}}},
	}
	md := &machineDeployment{
		app:           &flaps.App{Organization: flaps.AppOrganizationInfo{InternalNumericID: 7}},
		skipDNSChecks: true,
		uiexClient: &mock.UiexClient{UpdateReleaseFunc: func(ctx context.Context, _ string, _ string, _ any) (*uiex.Release, error) {
			assertOrg(ctx)
			return &uiex.Release{}, nil
		}},
		io:              ios,
		colorize:        ios.ColorScheme(),
		flapsClient:     client,
		apiClient:       webClient,
		strategy:        "canary",
		appConfig:       &appconfig.Config{},
		machineSet:      machine.NewMachineSet(client, ios, "", client.machines, false),
		skipSmokeChecks: true,
		waitTimeout:     1 * time.Second,
	}

	// Shorten the NATS timeout since it's likely to require the fallback in CI
	natsConnectTimeout = md.waitTimeout

	ctx := context.Background()
	ctx = iostreams.NewContext(ctx, ios)
	ctx = flapsutil.NewContextWithClient(ctx, client)
	err := md.DeployMachinesApp(ctx)
	assert.NoError(t, err)
	require.Positive(t, checks.Load())
}

func TestVolumePlacementCapacitySuggestion(t *testing.T) {
	placementErr := &flaps.FlapsError{
		OriginalError: errors.New("failed_precondition: insufficient resources for volumes"),
		ResponseBody:  []byte(`{"status":"volume_placement_capacity"}`),
		FlyRequestId:  "request-id",
	}

	t.Run("adds deploy advice and preserves Flaps metadata", func(t *testing.T) {
		err := withVolumePlacementCapacitySuggestion(fmt.Errorf("failed to create machine: %w", placementErr))

		require.ErrorIs(t, err, placementErr)
		require.Equal(t, "request-id", flaps.GetErrorRequestID(err))
		require.Contains(t, flyerr.GetErrorSuggestion(err), "Try again later")
		require.Contains(t, flyerr.GetErrorSuggestion(err), "fly volume create")
		require.Contains(t, flyerr.GetErrorSuggestion(err), "empty volume")
	})

	t.Run("leaves unrelated errors unchanged", func(t *testing.T) {
		err := errors.New("machine launch failed")

		require.Same(t, err, withVolumePlacementCapacitySuggestion(err))
	})
}

func TestFirstDeployProvisioningUsesAppOrganization(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{
		AppName: "first-deploy", PrimaryRegion: "iad",
		Services: []appconfig.Service{{Protocol: "tcp", InternalPort: 8080}},
		Mounts:   []appconfig.Mount{{Source: "data", Destination: "/data"}},
	})
	require.NoError(t, err)
	md.app.Organization.InternalNumericID = 7
	md.io, _, _, _ = iostreams.Test()
	md.colorize = md.io.ColorScheme()
	md.isFirstDeploy = true
	check := authtest.Organization(t, 7)
	var calls []string
	md.flapsClient = &mock.FlapsClient{
		GetIPAssignmentsFunc: func(ctx context.Context, _ string) (*flaps.ListIPAssignmentsResponse, error) {
			check(ctx)
			calls = append(calls, "list")
			return &flaps.ListIPAssignmentsResponse{}, nil
		},
		AssignIPFunc: func(ctx context.Context, _ string, req flaps.AssignIPRequest) (*flaps.AssignIPResponse, error) {
			check(ctx)
			calls = append(calls, string(req.Type))
			return &flaps.AssignIPResponse{IP: new("test-ip")}, nil
		},
		CreateVolumeFunc: func(ctx context.Context, _ string, req fly.CreateVolumeRequest) (*fly.Volume, error) {
			check(ctx)
			calls = append(calls, req.Name)
			return &fly.Volume{}, nil
		},
	}
	require.NoError(t, md.provisionFirstDeploy(t.Context(), "shared", "test-org"))
	require.Equal(t, []string{"list", string(flaps.IPAssignmentTypeV6), string(flaps.IPAssignmentTypeSharedV4), "data"}, calls)
}

func TestRestartUsesScopedLatestReleaseImage(t *testing.T) {
	check := authtest.Organization(t, 7)
	ios, _, _, _ := iostreams.Test()
	client := &mockFlapsClient{}
	md := &machineDeployment{
		restartOnly: true, app: &flaps.App{Name: "restart", Organization: flaps.AppOrganizationInfo{InternalNumericID: 7}},
		machineSet: machine.NewMachineSet(client, ios, "restart", []*fly.Machine{{ID: "old", Config: &fly.MachineConfig{Image: "older-image"}}}, false),
		uiexClient: &mock.UiexClient{ListReleasesFunc: func(ctx context.Context, app string, count int) ([]uiex.Release, error) {
			check(ctx)
			require.Equal(t, "restart", app)
			require.Equal(t, 1, count)
			return []uiex.Release{{ImageRef: "latest-image"}}, nil
		}},
	}
	require.NoError(t, md.setImg(t.Context()))
	require.Equal(t, "latest-image", md.img)
}

func TestSingleMachineHint(t *testing.T) {
	mark := func(s string) string { return "<" + s + ">" }

	assert.Equal(t,
		"A second machine was created for high availability. To run a single machine instead:\n  <fly scale count 1 --yes -a my-app>",
		singleMachineHint("my-app", []string{"app"}, false, mark))
	assert.Equal(t,
		"A second machine was created for high availability. To run a single machine instead:\n  <fly scale count web=1 --yes -a my-app>",
		singleMachineHint("my-app", []string{"web"}, false, mark))
	// Several groups share one command, and "app" is then named like the rest.
	assert.Equal(t,
		"A second machine was created for high availability. To run a single machine instead:\n  <fly scale count api=1 app=1 --yes -a my-app>",
		singleMachineHint("my-app", []string{"api", "app"}, false, mark))
	// scale count needs a complete release, so a failed deploy says to wait.
	assert.Equal(t,
		"A second machine may have been created for high availability. To run a single machine instead, run this after a successful deploy:\n  <fly scale count 1 --yes -a my-app>",
		singleMachineHint("my-app", []string{"app"}, true, mark))
}

func TestPostDeployDNSProxy(t *testing.T) {
	for _, tc := range []struct {
		name, proxy, bypass string
		drop, mismatch      bool
	}{
		{name: "direct"}, {name: "proxied", proxy: "http://proxy.invalid"},
		{name: "mismatch retries", proxy: "http://proxy.invalid", mismatch: true},
		{name: "direct unreachable resolver", drop: true},
		{name: "unreachable resolver", proxy: "http://proxy.invalid", bypass: ".fly.dev", drop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, key := range []string{"HTTP_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
				t.Setenv(key, "")
			}
			t.Setenv("HTTPS_PROXY", tc.proxy)
			t.Setenv("NO_PROXY", tc.bypass)
			sock, err := net.ListenPacket("udp4", "127.0.0.1:0")
			require.NoError(t, err)
			var a, aaaa atomic.Int32
			ready := make(chan struct{})
			server := dns.Server{PacketConn: sock, NotifyStartedFunc: func() { close(ready) }, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
				reply := new(dns.Msg).SetReply(q)
				if q.Question[0].Qtype == dns.TypeA {
					n := a.Add(1)
					if tc.drop {
						return
					}
					if !tc.mismatch || n > 1 {
						reply.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET}, A: net.IPv4(192, 0, 2, 1)}}
					}
				} else {
					aaaa.Add(1)
				}
				assert.NoError(t, w.WriteMsg(reply))
			})}
			go func() { assert.NoError(t, server.ActivateAndServe()) }()
			<-ready
			defer server.Shutdown()
			ios, _, _, stderr := iostreams.Test()
			md := machineDeployment{app: &flaps.App{}, appConfig: &appconfig.Config{AppName: "dns-test", HTTPService: &appconfig.HTTPService{InternalPort: 8080}}, colorize: ios.ColorScheme()}
			ctx := flapsutil.NewContextWithClient(iostreams.NewContext(t.Context(), ios), &mock.FlapsClient{GetIPAssignmentsFunc: func(context.Context, string) (*flaps.ListIPAssignmentsResponse, error) {
				return &flaps.ListIPAssignmentsResponse{IPs: []flaps.IPAssignment{{IP: "192.0.2.1", Shared: true}}}, nil
			}})
			if tc.drop && tc.proxy == "" {
				ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
				defer cancel()
				err := md.checkDNS(ctx, sock.LocalAddr().String())
				require.Error(t, err)
				require.NotZero(t, a.Load())
				require.NotContains(t, stderr.String(), "Skipping DNS verification")

				return
			}
			require.NoError(t, md.checkDNS(ctx, sock.LocalAddr().String()))
			if tc.drop {
				require.EqualValues(t, 1, a.Load())
				require.Zero(t, aaaa.Load())
				require.Contains(t, stderr.String(), "Skipping DNS verification")
			} else {
				require.EqualValues(t, 1, aaaa.Load())
				if tc.mismatch {
					require.EqualValues(t, 2, a.Load())
				}
				require.Contains(t, stderr.String(), "DNS configuration verified")
			}
		})
	}
}

// deploysDisabledUpdateClient fails Update the way flyd does when deploys to
// the Machine's host are disabled.
type deploysDisabledUpdateClient struct {
	*mockFlapsClient
}

func (c *deploysDisabledUpdateClient) Update(ctx context.Context, appName string, builder fly.LaunchMachineInput, nonce string) (*fly.Machine, error) {
	return nil, &flaps.FlapsError{
		OriginalError: errors.New("failed_precondition: deploys to this host are temporarily disabled, " +
			"usually because of maintenance. The Machine's attached volume keeps it on this host"),
		ResponseStatusCode: http.StatusPreconditionFailed,
	}
}

func TestUpdateMachineDeploysDisabledWithVolume(t *testing.T) {
	ios, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), ios)
	md := &machineDeployment{
		app:         &flaps.App{Name: "test-app"},
		io:          ios,
		colorize:    ios.ColorScheme(),
		flapsClient: &deploysDisabledUpdateClient{mockFlapsClient: &mockFlapsClient{}},
	}
	lm := machine.NewLeasableMachine(md.flapsClient, ios, "test-app", &fly.Machine{
		ID:         "m1",
		LeaseNonce: "m1-nonce",
		Config: &fly.MachineConfig{
			Mounts: []fly.MachineMount{{Volume: "vol_1", Path: "/data"}},
		},
	}, false)
	entry := &machineUpdateEntry{
		leasableMachine: lm,
		launchInput:     &fly.LaunchMachineInput{ID: "m1", Config: &fly.MachineConfig{}},
	}

	logger := statuslogger.Create(ctx, 1, false)
	defer logger.Destroy(false)
	err := md.updateMachine(ctx, entry, logger.Line(0))

	var unrecoverable *unrecoverableError
	require.ErrorAs(t, err, &unrecoverable, "retrying the deploy can't help while deploys are disabled")
	require.ErrorContains(t, err, "deploys to this host are temporarily disabled")
}
