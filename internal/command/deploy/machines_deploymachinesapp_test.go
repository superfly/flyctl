package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Khan/genqlient/graphql"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/requestauth/authtest"
	"github.com/superfly/flyctl/internal/statuslogger"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/iostreams"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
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

	current, desired = selectCanary([]*fly.Machine{a}, []*fly.Machine{wantA, wantA})
	require.Nil(t, current)
	require.Nil(t, desired)

	destroying := &fly.Machine{ID: a.ID, State: fly.MachineStateDestroying}
	for _, live := range [][]*fly.Machine{nil, {unplanned}, {unplanned, b}, {destroying, b}} {
		current, desired = selectCanary(live, []*fly.Machine{wantA, wantB})
		require.Nil(t, current)
		require.Nil(t, desired)
	}
}

func TestFilteredCanaryRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, wantErr        string
		omitAfter, wantLists int
	}{
		{"complete", "", 0, 2},
		{"missing after canary", "missing after canary refresh", 1, 2},
		{"stale canary", "cannot confirm applied canary update", 0, 2},
		{"missing on retry", "update denied", 1, 3},
		{"sibling lease missing", "machine not found", 2, 4},
		{"lease reacquired", "machine not found", 2, 3},
		{"lease conflict", "machine not found", 2, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := withQuietIOStreams(t.Context())
			ios := iostreams.FromContext(ctx)
			first, second := t.Name()+"-a", t.Name()+"-b"
			t.Cleanup(func() {
				healthChecksPassed.Delete(first)
				healthChecksPassed.Delete(second)
			})
			current := &fly.MachineConfig{Image: "old"}
			var updates []string
			var lists, launches, leaseAttempts int
			client := &mock.FlapsClient{
				ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
					lists++
					live := []*fly.Machine{{ID: "excluded", State: "started"}}
					if tc.omitAfter > 0 && lists > tc.omitAfter {
						return live, nil
					}

					return append(live,
						&fly.Machine{ID: first, State: "started", HostStatus: fly.HostStatusOk, Config: current},
						&fly.Machine{ID: second, State: "started", HostStatus: fly.HostStatusOk, Config: &fly.MachineConfig{Image: "old"}},
					), nil
				},
				AcquireLeaseFunc: func(_ context.Context, _, id string, _ *int) (*fly.MachineLease, error) {
					assert.Contains(t, []string{first, second}, id)
					leaseAttempts++
					if (id == second && tc.name == "sibling lease missing") ||
						((tc.name == "lease reacquired" || tc.name == "lease conflict") && leaseAttempts <= 2) {
						return nil, &flaps.FlapsError{ResponseStatusCode: 404, OriginalError: errors.New("machine not found")}
					}
					if tc.name == "lease conflict" {
						return nil, &flaps.FlapsError{ResponseStatusCode: 409, OriginalError: errors.New("lease currently held by another deploy")}
					}

					return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: id}}, nil
				},
				ReleaseLeaseFunc: func(_ context.Context, _, id, nonce string) error {
					assert.Equal(t, id, nonce)
					return nil
				},
				UpdateFunc: func(_ context.Context, _ string, in fly.LaunchMachineInput, nonce string) (*fly.Machine, error) {
					assert.Equal(t, in.ID, nonce)
					updates = append(updates, in.ID)
					if tc.name == "missing on retry" || tc.name == "lease reacquired" {
						return nil, &flaps.FlapsError{ResponseStatusCode: 403, OriginalError: errors.New("update denied")}
					}
					if in.ID == first && tc.name != "stale canary" {
						current = in.Config
					}

					return &fly.Machine{ID: in.ID, Config: in.Config, State: "started"}, nil
				},
				LaunchFunc: func(context.Context, string, fly.LaunchMachineInput) (*fly.Machine, error) {
					launches++

					return nil, errors.New("unexpected launch")
				},
				GetProcessesFunc: func(context.Context, string, string) (fly.MachinePsResponse, error) {
					return fly.MachinePsResponse{}, nil
				},
			}
			ctx = flapsutil.NewContextWithClient(ctx, client)
			md := &machineDeployment{
				app: &flaps.App{Name: "test"}, appConfig: &appconfig.Config{AppName: "test"},
				io: ios, colorize: ios.ColorScheme(), flapsClient: client, strategy: "canary", deployRetries: 1,
				deployRetryBackoff: func(int) time.Duration { return 0 },
				leaseTimeout:       time.Minute, leaseDelayBetween: time.Hour, maxUnavailable: 1,
				skipHealthChecks: true, skipSmokeChecks: true,
			}
			var entries machineUpdateEntries
			for _, id := range []string{first, second} {
				entries = append(entries, &machineUpdateEntry{
					leasableMachine: machine.NewLeasableMachine(client, ios, "test", &fly.Machine{ID: id}, false),
					launchInput:     &fly.LaunchMachineInput{Config: &fly.MachineConfig{Image: "new"}},
				})
			}
			err := md.updateExistingMachines(ctx, entries)
			if tc.wantErr == "" {
				require.NoError(t, err)
				require.Equal(t, []string{first, second}, updates)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
				if tc.name == "lease conflict" {
					require.Empty(t, updates)
				} else {
					require.Equal(t, []string{first}, updates)
				}
			}
			require.Zero(t, launches)
			require.Equal(t, tc.wantLists, lists)
		})
	}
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

func TestRestartSkipsStaticsSetup(t *testing.T) {
	ios, _, _, _ := iostreams.Test()
	client := &mockFlapsClient{machines: []*fly.Machine{{
		ID: "m1", HostStatus: fly.HostStatusOk, State: fly.MachineStateStarted,
		Config: &fly.MachineConfig{Image: "deployed", Statics: []*fly.Static{{GuestPath: "/fly-statics/app/2/0/", TigrisBucket: "bucket"}}},
	}}}
	ctx := flapsutil.NewContextWithClient(iostreams.NewContext(t.Context(), ios), client)
	var statuses []string
	md := &machineDeployment{
		app: &flaps.App{Name: "app"}, appConfig: &appconfig.Config{AppName: "app", Statics: []appconfig.Static{{GuestPath: "public"}}},
		io: ios, colorize: ios.ColorScheme(), flapsClient: client,
		machineSet:  machine.NewMachineSet(client, ios, "app", client.machines, false),
		restartOnly: true, strategy: "rolling", waitTimeout: time.Second, maxUnavailable: 1,
		skipDNSChecks: true, skipHealthChecks: true, skipSmokeChecks: true,
		releaseId: "release",
		uiexClient: &mock.UiexClient{
			GetOrganizationFunc: func(context.Context, string) (*uiex.Organization, error) {
				return nil, errors.New("restart should not need bucket access")
			},
			UpdateReleaseFunc: func(_ context.Context, _, status string, _ any) (*uiex.Release, error) {
				statuses = append(statuses, status)

				return &uiex.Release{}, nil
			},
		},
	}
	require.NoError(t, md.DeployMachinesApp(ctx))
	require.Equal(t, []string{"running", "complete"}, statuses)
	require.Equal(t, 1, client.updateCalls)
}

func TestFailedStaticsUploadEndsRelease(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("AWS_CONFIG_FILE", "unused")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "unused")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	for _, want := range []string{"failed", "interrupted"} {
		t.Run(want, func(t *testing.T) {
			ios, _, _, _ := iostreams.Test()
			ctx, cancel := context.WithCancel(iostreams.NewContext(t.Context(), ios))
			defer cancel()
			ctx = flyutil.NewContextWithClient(ctx, &mock.Client{GenqClientFunc: func() graphql.Client {
				return mock.GraphQLClient(func(_ context.Context, req *graphql.Request, resp *graphql.Response) error {
					switch req.OpName {
					case "ListOrganizationAddOns":
						return json.Unmarshal([]byte(`{"organization":{"addOns":{"nodes":[{"name":"bucket","options":{"public":true},"metadata":{"fly-statics-app-id":"7","fly-statics-bucket-name":"bucket","fly-statics-tokenized-auth":"fixture"}}]}}}`), resp.Data)
					case "CreateLimitedAccessToken":
						return json.Unmarshal([]byte(`{"createLimitedAccessToken":{"limitedAccessToken":{"tokenHeader":"fixture"}}}`), resp.Data)
					default:
						return fmt.Errorf("unexpected query %s", req.OpName)
					}
				})
			}})
			var statuses []string
			md := &machineDeployment{
				io: ios, app: &flaps.App{Name: "app", InternalNumericID: 7},
				appConfig:  &appconfig.Config{Statics: []appconfig.Static{{GuestPath: "missing-local-path"}}},
				machineSet: machine.NewMachineSet(nil, ios, "app", nil, false),
				releaseId:  "release", skipDNSChecks: true,
				uiexClient: &mock.UiexClient{
					GetOrganizationFunc: func(context.Context, string) (*uiex.Organization, error) { return &uiex.Organization{Slug: "org"}, nil },
					UpdateReleaseFunc: func(ctx context.Context, id, status string, metadata any) (*uiex.Release, error) {
						require.NoError(t, ctx.Err())
						require.Equal(t, "release", id)
						statuses = append(statuses, status)
						if status == "running" && want == "interrupted" {
							cancel()
						}
						if status == "failed" {
							require.NotContains(t, metadata.(*fly.ReleaseMetadata).PostDeploymentInfo.Error, "missing-local-path")
						}

						return &uiex.Release{}, nil
					},
				},
			}
			err := md.DeployMachinesApp(ctx)
			if want == "interrupted" {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.ErrorContains(t, err, "missing-local-path")
			}
			require.Equal(t, []string{"running", want}, statuses)
		})
	}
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

func TestCheckDNSDeniedWrites(t *testing.T) {
	for _, key := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy"} {
		t.Setenv(key, "")
	}
	denied := &net.OpError{Op: "write", Net: "udp", Err: os.NewSyscallError("write", syscall.EPERM)}
	wrapped := fmt.Errorf("exchange: %w", denied)
	read := &net.OpError{Op: "read", Net: "udp", Err: syscall.EPERM}
	tcp := &net.OpError{Op: "write", Net: "tcp", Err: syscall.EPERM}
	access := &net.OpError{Op: "write", Net: "udp", Err: syscall.EACCES}
	for _, tc := range []struct {
		name string
		// A nil error in this sequence means an empty answer. After the
		// sequence, the resolver returns the expected records.
		failures []error
		stop     bool
	}{
		{"first three writes denied", []error{denied, denied, wrapped}, true},
		{"third write succeeds", []error{denied, denied}, false},
		{"lost reply between denials", []error{denied, context.DeadlineExceeded, denied, denied, denied}, false},
		{"prior answer", []error{nil, denied, denied, denied}, false},
		{"read failure", []error{read, read, read}, false},
		{"TCP write", []error{tcp, tcp, tcp}, false},
		{"different errno", []error{access, access, access}, false},
		{"similar text", []error{denied, denied, errors.New(denied.Error())}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ios, _, _, stderr := iostreams.Test()
				md := machineDeployment{app: &flaps.App{}, appConfig: &appconfig.Config{AppName: "dns-test", HTTPService: &appconfig.HTTPService{InternalPort: 8080}}, colorize: ios.ColorScheme()}
				ctx := flapsutil.NewContextWithClient(iostreams.NewContext(t.Context(), ios), &mock.FlapsClient{GetIPAssignmentsFunc: func(context.Context, string) (*flaps.ListIPAssignmentsResponse, error) {
					return &flaps.ListIPAssignmentsResponse{IPs: []flaps.IPAssignment{{IP: "192.0.2.1", Shared: true}}}, nil
				}})
				var a, aaaa int
				err := md.checkDNSWithExchange(ctx, "resolver", func(_ context.Context, q *dns.Msg, _ string) (*dns.Msg, time.Duration, error) {
					reply := new(dns.Msg).SetReply(q)
					if q.Question[0].Qtype == dns.TypeAAAA {
						aaaa++
						return reply, 0, nil
					}
					a++
					if a <= len(tc.failures) {
						if err := tc.failures[a-1]; err != nil {
							return nil, 0, err
						}

						return reply, 0, nil
					}
					reply.Answer = []dns.RR{&dns.A{A: net.IPv4(192, 0, 2, 1)}}

					return reply, 0, nil
				})
				if tc.stop {
					require.ErrorIs(t, err, wrapped)
					require.Equal(t, 3, a)
					require.Zero(t, aaaa)
					require.Contains(t, stderr.String(), "DNS verification failed: "+wrapped.Error())
					require.Contains(t, stderr.String(), "Your app is deployed.")
					require.NotContains(t, stderr.String(), "propagate")
				} else {
					require.NoError(t, err)
					require.Equal(t, len(tc.failures)+1, a)
					require.Equal(t, 1, aaaa)
					require.Contains(t, stderr.String(), "DNS configuration verified")
				}
			})
		})
	}
}

func TestCheckDNSTracesOnlyTheFinalFailure(t *testing.T) {
	for _, key := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy"} {
		t.Setenv(key, "")
	}

	for _, tc := range []struct {
		name     string
		appears  bool
		status   codes.Code
		failures int
	}{
		{name: "record appears on a retry", appears: true, status: codes.Unset},
		{name: "record never appears", status: codes.Error, failures: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			previous := otel.GetTracerProvider()
			otel.SetTracerProvider(provider)
			t.Cleanup(func() {
				otel.SetTracerProvider(previous)
				_ = provider.Shutdown(context.Background())
			})

			sock, err := net.ListenPacket("udp4", "127.0.0.1:0")
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			var queries atomic.Int32
			ready := make(chan struct{})
			server := dns.Server{PacketConn: sock, NotifyStartedFunc: func() { close(ready) }, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
				reply := new(dns.Msg).SetReply(q)
				if q.Question[0].Qtype == dns.TypeA && queries.Add(1) > 1 {
					if tc.appears {
						reply.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET}, A: net.IPv4(192, 0, 2, 1)}}
					} else {
						// Give up here instead of retrying for a minute. The
						// client still reads the reply to this query.
						cancel()
					}
				}
				assert.NoError(t, w.WriteMsg(reply))
			})}
			go func() { assert.NoError(t, server.ActivateAndServe()) }()
			<-ready
			defer server.Shutdown()

			ios, _, _, _ := iostreams.Test()
			md := machineDeployment{app: &flaps.App{}, appConfig: &appconfig.Config{AppName: "dns-test", HTTPService: &appconfig.HTTPService{InternalPort: 8080}}, colorize: ios.ColorScheme()}
			ctx = flapsutil.NewContextWithClient(iostreams.NewContext(ctx, ios), &mock.FlapsClient{GetIPAssignmentsFunc: func(context.Context, string) (*flaps.ListIPAssignmentsResponse, error) {
				return &flaps.ListIPAssignmentsResponse{IPs: []flaps.IPAssignment{{IP: "192.0.2.1", Shared: true}}}, nil
			}})

			err = md.checkDNS(ctx, sock.LocalAddr().String())
			if tc.appears {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, context.Canceled)
			}
			require.EqualValues(t, 2, queries.Load())

			spans := recorder.Ended()
			require.Len(t, spans, 1)
			require.Equal(t, "check_dns", spans[0].Name())
			require.Equal(t, tc.status, spans[0].Status().Code)
			require.Len(t, spans[0].Events(), tc.failures)
			require.Contains(t, spans[0].Attributes(), attribute.Int("attempts", 2))
			if tc.failures > 0 {
				require.Equal(t, "v4 response count mismatch", spans[0].Status().Description)
				require.Contains(t, spans[0].Events()[0].Attributes, attribute.String("exception.message", "v4 response count mismatch"))
			}
		})
	}
}

func TestCheckDNSManyIPv6Addresses(t *testing.T) {
	for _, key := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy"} {
		t.Setenv(key, "")
	}

	for _, tc := range []struct {
		name               string
		addresses, answers int
		verified           bool
	}{
		{name: "every address at the limit", addresses: 10, answers: 10, verified: true},
		{name: "answer capped at the limit", addresses: 12, answers: 10, verified: true},
		{name: "every address past the limit", addresses: 12, answers: 12, verified: true},
		{name: "fewer than the limit", addresses: 12, answers: 9},
		{name: "missing below the limit", addresses: 3, answers: 2},
		{name: "more than the app has", addresses: 2, answers: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sock, err := net.ListenPacket("udp4", "127.0.0.1:0")
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			var queries atomic.Int32
			ready := make(chan struct{})
			server := dns.Server{PacketConn: sock, NotifyStartedFunc: func() { close(ready) }, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
				reply := new(dns.Msg).SetReply(q)
				if q.Question[0].Qtype == dns.TypeAAAA {
					for i := range tc.answers {
						reply.Answer = append(reply.Answer, &dns.AAAA{Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeAAAA, Class: dns.ClassINET}, AAAA: net.ParseIP(fmt.Sprintf("2001:db8::%x", i+1))})
					}
					// Like a resolver, so that 12 answers fit in a UDP reply.
					reply.Compress = true
					if queries.Add(1) > 1 {
						// Give up here instead of retrying for a minute. The
						// client still reads the reply to this query.
						cancel()
					}
				}
				assert.NoError(t, w.WriteMsg(reply))
			})}
			go func() { assert.NoError(t, server.ActivateAndServe()) }()
			<-ready
			defer server.Shutdown()

			ios, _, _, stderr := iostreams.Test()
			md := machineDeployment{app: &flaps.App{}, appConfig: &appconfig.Config{AppName: "dns-test", HTTPService: &appconfig.HTTPService{InternalPort: 8080}}, colorize: ios.ColorScheme()}
			ctx = flapsutil.NewContextWithClient(iostreams.NewContext(ctx, ios), &mock.FlapsClient{GetIPAssignmentsFunc: func(context.Context, string) (*flaps.ListIPAssignmentsResponse, error) {
				var ips []flaps.IPAssignment
				for i := range tc.addresses {
					ips = append(ips, flaps.IPAssignment{IP: fmt.Sprintf("2001:db8::%x", i+1), Region: "global"})
				}

				return &flaps.ListIPAssignmentsResponse{IPs: ips}, nil
			}})

			err = md.checkDNS(ctx, sock.LocalAddr().String())
			if tc.verified {
				require.NoError(t, err)
				require.EqualValues(t, 1, queries.Load())
				require.Contains(t, stderr.String(), "DNS configuration verified")

				return
			}
			require.ErrorIs(t, err, context.Canceled)
			require.EqualValues(t, 2, queries.Load())
			require.Contains(t, stderr.String(), "DNS verification failed")
		})
	}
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
		loseFirst           bool
		refuse              uint16
	}{
		{name: "direct"}, {name: "proxied", proxy: "http://proxy.invalid"},
		{name: "mismatch retries", proxy: "http://proxy.invalid", mismatch: true},
		{name: "lost reply retries", loseFirst: true},
		{name: "direct unreachable resolver", drop: true},
		{name: "unreachable resolver", proxy: "http://proxy.invalid", bypass: ".fly.dev", drop: true},
		{name: "refused A query", refuse: dns.TypeA}, {name: "refused AAAA query", refuse: dns.TypeAAAA},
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
					if tc.drop || tc.loseFirst && n == 1 {
						return
					}
					if !tc.mismatch || n > 1 {
						reply.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET}, A: net.IPv4(192, 0, 2, 1)}}
					}
				} else {
					aaaa.Add(1)
				}
				if q.Question[0].Qtype == tc.refuse {
					reply = new(dns.Msg).SetRcode(q, dns.RcodeRefused)
				}
				assert.NoError(t, w.WriteMsg(reply))
			})}
			go func() { assert.NoError(t, server.ActivateAndServe()) }()
			<-ready
			defer server.Shutdown()
			ios, _, _, stderr := iostreams.Test()
			md := machineDeployment{app: &flaps.App{}, appConfig: &appconfig.Config{AppName: "dns-test", HTTPService: &appconfig.HTTPService{InternalPort: 8080}}, colorize: ios.ColorScheme()}
			ctx := flapsutil.NewContextWithClient(iostreams.NewContext(t.Context(), ios), &mock.FlapsClient{GetIPAssignmentsFunc: func(context.Context, string) (*flaps.ListIPAssignmentsResponse, error) {
				ips := []flaps.IPAssignment{{IP: "192.0.2.1", Shared: true}}
				if tc.refuse != 0 {
					ips = append(ips, flaps.IPAssignment{IP: "2001:db8::1", Region: "global"})
				}

				return &flaps.ListIPAssignmentsResponse{IPs: ips}, nil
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
				require.Contains(t, stderr.String(), "Skipping DNS verification because the public resolver could not be reached directly.")
			} else if tc.refuse != 0 {
				require.EqualValues(t, 1, a.Load())
				if tc.refuse == dns.TypeA {
					require.Zero(t, aaaa.Load())
				} else {
					require.EqualValues(t, 1, aaaa.Load())
				}
				require.Contains(t, stderr.String(), "Skipping DNS verification because the public resolver refused the query.")
			} else {
				require.EqualValues(t, 1, aaaa.Load())
				if tc.mismatch || tc.loseFirst {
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

func TestUpdateMachineRefused(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		status        int
		refused       bool
	}{
		{"invalid service", "Services [0] Checks [0] HTTP method is not included in the list", http.StatusUnprocessableEntity, true},
		{"plan limit", "Performance Machines aren't included in the Free plan.", http.StatusUnprocessableEntity, true},
		{"invalid guest", "invalid config.guest.memory_mb, cannot exceed 2048 MiB", http.StatusBadRequest, true},
		{"image config too large", "unsupported image: image config is 3000000 bytes; the limit is 2097152 bytes", http.StatusBadRequest, true},
		{"request too large", "http: request body too large", http.StatusBadRequest, true},
		{"registry rate limit", "failed to get manifest example.com/app:latest: request failed: rate limit exceeded", http.StatusBadRequest, false},
		{"replace in progress", "aborted: machine is replacing: concurrent update in progress", http.StatusConflict, false},
	} {
		for _, mounts := range [][]fly.MachineMount{nil, {{Volume: "vol_1", Path: "/data"}}} {
			t.Run(fmt.Sprintf("%s/%d mounts", tc.name, len(mounts)), func(t *testing.T) {
				ios, _, _, _ := iostreams.Test()
				ctx := iostreams.NewContext(t.Context(), ios)
				refusal := &flaps.FlapsError{OriginalError: errors.New(tc.message), ResponseStatusCode: tc.status}
				calls := 0
				md := &machineDeployment{
					app:      &flaps.App{Name: "test-app"},
					io:       ios,
					colorize: ios.ColorScheme(),
					flapsClient: &mock.FlapsClient{
						UpdateFunc: func(context.Context, string, fly.LaunchMachineInput, string) (*fly.Machine, error) {
							calls++

							return nil, fmt.Errorf("failed to update VM m1: %w", refusal)
						},
					},
				}
				entry := &machineUpdateEntry{
					leasableMachine: machine.NewLeasableMachine(md.flapsClient, ios, "test-app", &fly.Machine{
						ID:         "m1",
						LeaseNonce: "m1-nonce",
						Config:     &fly.MachineConfig{Mounts: mounts},
					}, false),
					launchInput: &fly.LaunchMachineInput{ID: "m1", Config: &fly.MachineConfig{}},
				}

				logger := statuslogger.Create(ctx, 1, false)
				defer logger.Destroy(false)
				err := md.updateMachine(ctx, entry, logger.Line(0))

				require.ErrorIs(t, err, refusal)
				var unrecoverable *unrecoverableError
				require.Equal(t, tc.refused, errors.As(err, &unrecoverable))
				require.Equal(t, 1, calls)
			})
		}
	}
}
