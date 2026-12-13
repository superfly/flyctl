package deploy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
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

func TestSelectCanary(t *testing.T) {
	unplanned := &fly.Machine{ID: "excluded", State: fly.MachineStateStarted}
	a := &fly.Machine{ID: "a", State: fly.MachineStateStopped}
	b := &fly.Machine{ID: "b", State: fly.MachineStateStarted}
	c := &fly.Machine{ID: "c", State: fly.MachineStateStarted}
	wantA := &fly.Machine{ID: a.ID, State: fly.MachineStateStarted}
	wantB := &fly.Machine{ID: b.ID, State: fly.MachineStateStopped}
	wantC := &fly.Machine{ID: c.ID, State: fly.MachineStateStarted}

	// Use live state and list order, even if the plan has different states and order.
	current, desired := selectCanary([]*fly.Machine{unplanned, a, b, c}, []*fly.Machine{wantC, wantB, wantA})
	require.Same(t, b, current)
	require.Same(t, wantB, desired)

	current, desired = selectCanary([]*fly.Machine{unplanned, a}, []*fly.Machine{wantA})
	require.Same(t, a, current)
	require.Same(t, wantA, desired)

	for _, live := range [][]*fly.Machine{nil, {unplanned}, {unplanned, b}} {
		current, desired = selectCanary(live, []*fly.Machine{wantA, wantB})
		require.Nil(t, current)
		require.Nil(t, desired)
	}
}

func TestCanaryRefreshMissingTarget(t *testing.T) {
	m := &fly.Machine{ID: "planned"}
	plan := &AppState{Machines: []*fly.Machine{m}}
	md := &machineDeployment{strategy: "canary"}
	err := md.updateMachinesWRecovery(t.Context(), plan, &AppState{}, plan, nil, updateMachineSettings{pushForward: true})
	require.ErrorContains(t, err, "planned Machine planned missing after canary")
}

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
	require.ErrorContains(t, err, "could not find all planned Machines")
}

type blueGreenLeaseFailureClient struct {
	*mockFlapsClient
	leaseErr error
}

func (c *blueGreenLeaseFailureClient) AcquireLease(ctx context.Context, appName, id string, ttl *int) (*fly.MachineLease, error) {
	if id == "blocked" {
		return nil, c.leaseErr
	}

	return c.mockFlapsClient.AcquireLease(ctx, appName, id, ttl)
}

func TestBlueGreenDeployFailsSafelyWhenLeaseTargetCannotBeFound(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		wantAdvice bool
	}{
		{name: "machine not found", status: http.StatusNotFound, wantAdvice: true},
		{name: "lease conflict", status: http.StatusConflict},
	} {
		for _, retries := range []int{0, 2} {
			t.Run(fmt.Sprintf("%s with %d retries", tc.name, retries), func(t *testing.T) {
				leaseErr := &flaps.FlapsError{OriginalError: errors.New(tc.name), ResponseStatusCode: tc.status}
				machines := []*fly.Machine{{ID: "survivor"}, {ID: "blocked"}}
				client := &blueGreenLeaseFailureClient{mockFlapsClient: &mockFlapsClient{machines: machines}, leaseErr: leaseErr}
				ios, _, _, _ := iostreams.Test()
				md := &machineDeployment{
					app:           &flaps.App{Name: "test-app"},
					io:            ios,
					colorize:      ios.ColorScheme(),
					flapsClient:   client,
					machineSet:    machine.NewMachineSet(client, ios, "test-app", machines, false),
					strategy:      "bluegreen",
					deployRetries: retries,
					leaseTimeout:  time.Minute,
				}
				var entries machineUpdateEntries
				for _, lm := range md.machineSet.GetMachines() {
					entries = append(entries, &machineUpdateEntry{leasableMachine: lm, launchInput: &fly.LaunchMachineInput{}})
				}

				ctx := flapsutil.NewContextWithClient(t.Context(), client)
				err := md.updateExistingMachines(ctx, entries)
				require.ErrorIs(t, err, leaseErr)
				advice := flyerr.GetErrorSuggestion(err)
				if tc.wantAdvice {
					require.Contains(t, advice, "Run fly deploy again to build a fresh plan.")
				} else {
					require.Empty(t, advice)
				}
				require.Empty(t, client.leases)
				require.Empty(t, client.launchInputs)
				require.Empty(t, client.destroyCalls)
			})
		}
	}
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
