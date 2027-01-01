package imgsrc

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/requestauth/authtest"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/internal/uiex"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.uber.org/mock/gomock"
)

//go:generate go run go.uber.org/mock/mockgen -package imgsrc -destination flaps_mock_test.go github.com/superfly/flyctl/internal/flapsutil FlapsClient

func testingContext(t *testing.T) context.Context {
	ctx := context.Background()
	ctx = state.WithConfigDirectory(ctx, t.TempDir())

	return ctx
}

func TestValidateBuilder(t *testing.T) {
	ctx := testingContext(t)
	p := NewProvisionerUiexOrg(&uiex.Organization{})

	hasVolumes := false
	hasMachines := false
	flapsClient := mock.FlapsClient{
		GetVolumesFunc: func(ctx context.Context, appName string) ([]fly.Volume, error) {
			if hasVolumes {
				return []fly.Volume{{
					ID: "bigvolume",
				}}, nil
			} else {
				return []fly.Volume{}, nil
			}
		},
		ListFunc: func(ctx context.Context, appName, state string) ([]*fly.Machine, error) {
			if hasMachines {
				return []*fly.Machine{{
					ID:    "bigmachine",
					State: "started",
				}}, nil
			} else {
				return []*fly.Machine{}, nil
			}
		},
	}
	ctx = flapsutil.NewContextWithClient(ctx, &flapsClient)

	_, err := p.validateBuilder(ctx, nil)
	assert.EqualError(t, err, NoBuilderApp.Error())

	_, err = p.validateBuilder(ctx, &flaps.App{})
	assert.EqualError(t, err, NoBuilderVolume.Error())

	hasVolumes = true
	_, err = p.validateBuilder(ctx, &flaps.App{})
	assert.ErrorIs(t, err, NoBuilderMachine)

	hasMachines = true
	_, err = p.validateBuilder(ctx, &flaps.App{})
	assert.NoError(t, err)
}

func TestValidateBuilderAPIErrors(t *testing.T) {
	synctest.Test(t, testValidateBuilderAPIErrors)
}

func testValidateBuilderAPIErrors(t *testing.T) {
	ctx := testingContext(t)
	p := NewProvisionerUiexOrg(&uiex.Organization{})

	maxVolumeRetries := 3
	volumeRetries := 0
	volumesShouldFail := false

	maxMachineRetries := 3
	machineRetries := 0
	machinesShouldFail := false

	responseStatusCode := 500

	flapsClient := mock.FlapsClient{
		GetVolumesFunc: func(ctx context.Context, appName string) ([]fly.Volume, error) {
			if volumesShouldFail {
				volumeRetries += 1

				if volumeRetries < maxVolumeRetries {
					return nil, &flaps.FlapsError{
						ResponseStatusCode: responseStatusCode,
						ResponseBody:       []byte("internal server error"),
					}
				}
			}

			return []fly.Volume{{
				ID: "bigvolume",
			}}, nil

		},
		ListFunc: func(ctx context.Context, appName, state string) ([]*fly.Machine, error) {
			if machinesShouldFail {
				machineRetries += 1

				if machineRetries < maxMachineRetries {
					return nil, &flaps.FlapsError{
						ResponseStatusCode: responseStatusCode,
						ResponseBody:       []byte("internal server error"),
					}
				}
			}

			return []*fly.Machine{{
				ID:    "bigmachine",
				State: "started",
			}}, nil
		},
	}
	ctx = flapsutil.NewContextWithClient(ctx, &flapsClient)

	volumesShouldFail = true
	_, err := p.validateBuilder(ctx, &flaps.App{})
	assert.NoError(t, err)

	volumeRetries = 0
	maxVolumeRetries = 7
	_, err = p.validateBuilder(ctx, &flaps.App{})
	assert.Error(t, err)

	volumeRetries = 0
	responseStatusCode = 404
	// we should only try once if the error is not a server error
	_, err = p.validateBuilder(ctx, &flaps.App{})
	var flapsErr *flaps.FlapsError
	assert.True(t, errors.As(err, &flapsErr))
	assert.Equal(t, 404, flapsErr.ResponseStatusCode)
	assert.Equal(t, 1, volumeRetries)

	volumesShouldFail = false
	machinesShouldFail = true
	responseStatusCode = 500
	_, err = p.validateBuilder(ctx, &flaps.App{})
	assert.NoError(t, err)

	machineRetries = 0
	maxMachineRetries = 7
	_, err = p.validateBuilder(ctx, &flaps.App{})
	assert.Error(t, err)

	machineRetries = 0
	responseStatusCode = 404
	// we should only try once if the error is not a server error
	_, err = p.validateBuilder(ctx, &flaps.App{})
	assert.True(t, errors.As(err, &flapsErr))
	assert.Equal(t, 404, flapsErr.ResponseStatusCode)
	assert.Equal(t, 1, machineRetries)
}

func TestValidateBuilderNotStarted(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	client := NewMockFlapsClient(ctrl)

	ctx := testingContext(t)
	ctx = flapsutil.NewContextWithClient(ctx, client)

	provisioner := NewProvisionerUiexOrg(&uiex.Organization{})
	provisioner.useVolume = false

	client.EXPECT().List(gomock.Any(), gomock.Eq(""), gomock.Any()).Return([]*fly.Machine{
		{State: "stopped"},
	}, nil)
	machine, err := provisioner.validateBuilder(ctx, &flaps.App{})
	assert.ErrorIs(t, err, BuilderMachineNotStarted)
	assert.NotNil(t, machine, "Go functions usually return either a value or an error, but this is not")
}

func recordBuilderSpans(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()

	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		_ = provider.Shutdown(context.Background())
	})

	return recorder
}

func builderSpan(t *testing.T, recorder *tracetest.SpanRecorder, name string) sdktrace.ReadOnlySpan {
	t.Helper()

	for _, span := range recorder.Ended() {
		if span.Name() == name {
			return span
		}
	}
	require.Failf(t, "span not recorded", "no span named %q", name)

	return nil
}

// A missing or stopped builder is a normal start to a remote build, so it must
// not mark the validate_builder span as failed.
func TestValidateBuilderTrace(t *testing.T) {
	started := &fly.Machine{ID: "started", State: "started"}
	stopped := &fly.Machine{ID: "stopped", State: "stopped"}

	tests := []struct {
		name       string
		app        *flaps.App
		machines   []*fly.Machine
		wantErr    error
		wantState  string
		wantStatus codes.Code
		wantEvents []string
	}{
		{"no app", nil, nil, NoBuilderApp, "", codes.Unset, []string{"no builder app"}},
		{"started machine", &flaps.App{}, []*fly.Machine{started}, nil, "started", codes.Unset, nil},
		{"stopped machine", &flaps.App{}, []*fly.Machine{stopped}, BuilderMachineNotStarted, "stopped", codes.Unset, nil},
		{"two machines", &flaps.App{}, []*fly.Machine{stopped, stopped}, InvalidMachineCount, "", codes.Error, []string{"exception"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := recordBuilderSpans(t)
			ctx := flapsutil.NewContextWithClient(testingContext(t), &mock.FlapsClient{
				ListFunc: func(ctx context.Context, appName, state string) ([]*fly.Machine, error) {
					return tt.machines, nil
				},
			})
			p := NewProvisionerUiexOrg(&uiex.Organization{})
			p.useVolume = false

			_, err := p.validateBuilder(ctx, tt.app)
			require.ErrorIs(t, err, tt.wantErr)

			span := builderSpan(t, recorder, "validate_builder")
			assert.Equal(t, tt.wantStatus, span.Status().Code)
			var events []string
			for _, event := range span.Events() {
				events = append(events, event.Name)
			}
			assert.Equal(t, tt.wantEvents, events)
			if tt.wantState != "" {
				assert.Contains(t, span.Attributes(), attribute.String("builder_machine_state", tt.wantState))
			}
		})
	}
}

func TestValidateBuilderKind(t *testing.T) {
	buildkitMachine := &fly.Machine{ID: "buildkit", State: "started", Config: &fly.MachineConfig{
		Services: []fly.MachineService{{InternalPort: buildkitGRPCPort}},
	}}
	classicMachine := &fly.Machine{ID: "classic", State: "started", Config: &fly.MachineConfig{
		Services: []fly.MachineService{{InternalPort: 8080}},
	}}

	stopped := func(m *fly.Machine) *fly.Machine {
		c := *m
		c.State = "stopped"
		return &c
	}

	tests := []struct {
		name        string
		provisioner *Provisioner
		machine     *fly.Machine
		wantReplace bool
	}{
		{"classic build reuses classic builder", NewProvisionerUiexOrg(&uiex.Organization{}), classicMachine, false},
		{"classic build replaces buildkit builder", NewProvisionerUiexOrg(&uiex.Organization{}), buildkitMachine, true},
		{"buildkit build reuses buildkit builder", NewBuildkitProvisioner(&uiex.Organization{}, "", DefaultBuildkitImage), buildkitMachine, false},
		{"buildkit build replaces classic builder", NewBuildkitProvisioner(&uiex.Organization{}, "", DefaultBuildkitImage), classicMachine, true},
		{"classic build replaces stopped buildkit builder", NewProvisionerUiexOrg(&uiex.Organization{}), stopped(buildkitMachine), true},
		{"buildkit build replaces stopped classic builder", NewBuildkitProvisioner(&uiex.Organization{}, "", DefaultBuildkitImage), stopped(classicMachine), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testingContext(t)
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				GetVolumesFunc: func(ctx context.Context, appName string) ([]fly.Volume, error) {
					return []fly.Volume{{ID: "vol"}}, nil
				},
				ListFunc: func(ctx context.Context, appName, state string) ([]*fly.Machine, error) {
					return []*fly.Machine{tt.machine}, nil
				},
			})

			machine, err := tt.provisioner.validateBuilder(ctx, &flaps.App{})
			if tt.wantReplace {
				assert.ErrorIs(t, err, ShouldReplaceBuilderMachine)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.machine.ID, machine.ID)
			}
		})
	}
}

func TestDepotFallbackPreservesInvalidSharedBuilder(t *testing.T) {
	for _, replacement := range []*BuilderReplacement{nil, NewBuilderReplacement(&flaps.App{})} {
		recorder := recordBuilderSpans(t)
		ctx := flapsutil.NewContextWithClient(testingContext(t), &mock.FlapsClient{
			ListAppsFunc: func(context.Context, flaps.ListAppsRequest) ([]flaps.App, error) {
				return []flaps.App{{Name: "shared-builder"}}, nil
			},
			GetVolumesFunc: func(context.Context, string) ([]fly.Volume, error) { return nil, nil },
			DeleteAppFunc:  func(context.Context, string) error { t.Fatal("deleted shared builder"); return nil },
		})
		p := NewProvisionerUiexOrg(&uiex.Organization{})
		p.preserveExisting = true
		_, _, err := p.EnsureBuilder(ctx, "iad", replacement)
		require.ErrorIs(t, err, NoBuilderVolume)
		assert.Equal(t, codes.Error, builderSpan(t, recorder, "ensure_builder").Status().Code)
	}
}

func TestEnsureBuilderContinuesWhenInvalidBuilderWasAlreadyDeleted(t *testing.T) {
	for _, tc := range []struct {
		name, deleteError string
		recreate          bool
		status            int
		wantError         bool
	}{
		{name: "invalid builder already deleted", status: http.StatusNotFound, deleteError: "Could not find App"},
		{name: "forced replacement already deleted", recreate: true, status: http.StatusNotFound, deleteError: "Could not find App"},
		{name: "delete server error", status: http.StatusInternalServerError, deleteError: "delete failed", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testingContext(t)
			org := &uiex.Organization{Slug: "test-org", InternalNumericID: 7}
			owner := flaps.AppOrganizationInfo{InternalNumericID: 7}
			deleted := false
			created := false
			flapsClient := mock.FlapsClient{
				ListAppsFunc: func(context.Context, flaps.ListAppsRequest) ([]flaps.App, error) {
					return []flaps.App{{Name: "old-builder", ID: "old", Organization: owner}}, nil
				},
				GetVolumesFunc: func(context.Context, string) ([]fly.Volume, error) {
					return []fly.Volume{{ID: "vol"}}, nil
				},
				ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
					return []*fly.Machine{{ID: "one"}, {ID: "two"}}, nil
				},
				DeleteAppFunc: func(_ context.Context, name string) error {
					require.Equal(t, "old-builder", name)
					deleted = true

					return &flaps.FlapsError{ResponseStatusCode: tc.status, OriginalError: errors.New(tc.deleteError)}
				},
				CreateAppFunc: func(_ context.Context, req flaps.CreateAppRequest) (*flaps.App, error) {
					created = true

					return &flaps.App{Name: req.Name, ID: "new", Organization: owner}, nil
				},
				AssignIPFunc: func(context.Context, string, flaps.AssignIPRequest) (*flaps.AssignIPResponse, error) {
					return &flaps.AssignIPResponse{}, nil
				},
				WaitForAppFunc: func(context.Context, string) error { return nil },
				CreateVolumeFunc: func(_ context.Context, _ string, req fly.CreateVolumeRequest) (*fly.Volume, error) {
					return &fly.Volume{ID: "new-volume", Region: req.Region}, nil
				},
				LaunchFunc: func(_ context.Context, _ string, in fly.LaunchMachineInput) (*fly.Machine, error) {
					return &fly.Machine{ID: "new-machine", State: "started", Config: in.Config}, nil
				},
				WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error { return nil },
			}
			ctx = flapsutil.NewContextWithClient(ctx, &flapsClient)
			ctx = flyutil.NewContextWithClient(ctx, &mock.Client{})

			var replacement *BuilderReplacement
			if tc.recreate {
				replacement = NewBuilderReplacement(&flaps.App{Organization: owner})
			}
			machine, app, err := NewProvisionerUiexOrg(org).EnsureBuilder(ctx, "iad", replacement)
			require.True(t, deleted)
			if tc.wantError {
				require.ErrorContains(t, err, tc.deleteError)
				require.False(t, created)

				return
			}
			require.NoError(t, err)
			require.True(t, created)
			require.Equal(t, "new-machine", machine.ID)
			require.NotEqual(t, "old-builder", app.Name)
		})
	}
}

func TestEnsureBuilderRecoversWhenBuilderAppDisappearsDuringValidation(t *testing.T) {
	for _, tc := range []struct {
		name, failureStage string
		status             int
		wantCreated        bool
		successor          bool
	}{
		{name: "another deploy replaced the builder during validation", failureStage: "volumes", status: http.StatusNotFound, successor: true},
		{name: "missing builder app during volume validation", failureStage: "volumes", status: http.StatusNotFound, wantCreated: true},
		{name: "missing builder app during machine validation", failureStage: "machines", status: http.StatusNotFound, wantCreated: true},
		{name: "forbidden builder app during volume validation", failureStage: "volumes", status: http.StatusForbidden},
		{name: "forbidden builder app during machine validation", failureStage: "machines", status: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testingContext(t)
			org := &uiex.Organization{Slug: "test-org", InternalNumericID: 7}
			created := false
			deleted := false
			var launched fly.LaunchMachineInput
			apps := []flaps.App{{Name: "old-builder", ID: "old", Organization: flaps.AppOrganizationInfo{InternalNumericID: 7}}}
			validationError := func() error {
				if tc.successor {
					apps = []flaps.App{{Name: "new-builder", ID: "new", Organization: apps[0].Organization}}
				}
				return &flaps.FlapsError{
					ResponseStatusCode: tc.status,
					OriginalError:      errors.New("builder validation failed"),
				}
			}
			flapsClient := mock.FlapsClient{
				ListAppsFunc: func(context.Context, flaps.ListAppsRequest) ([]flaps.App, error) {
					return apps, nil
				},
				GetVolumesFunc: func(context.Context, string) ([]fly.Volume, error) {
					if tc.failureStage == "volumes" {
						return nil, validationError()
					}
					return []fly.Volume{{ID: "old-volume"}}, nil
				},
				ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
					return nil, validationError()
				},
				DeleteAppFunc: func(context.Context, string) error {
					deleted = true
					return nil
				},
				CreateAppFunc: func(_ context.Context, req flaps.CreateAppRequest) (*flaps.App, error) {
					created = true
					return &flaps.App{Name: req.Name}, nil
				},
				AssignIPFunc: func(context.Context, string, flaps.AssignIPRequest) (*flaps.AssignIPResponse, error) {
					return &flaps.AssignIPResponse{}, nil
				},
				WaitForAppFunc: func(context.Context, string) error { return nil },
				CreateVolumeFunc: func(_ context.Context, _ string, req fly.CreateVolumeRequest) (*fly.Volume, error) {
					return &fly.Volume{ID: "new-volume", Region: req.Region}, nil
				},
				LaunchFunc: func(_ context.Context, _ string, input fly.LaunchMachineInput) (*fly.Machine, error) {
					launched = input
					return &fly.Machine{ID: "new-machine", State: "started"}, nil
				},
				WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error { return nil },
			}
			ctx = flapsutil.NewContextWithClient(ctx, &flapsClient)

			provisioner := NewBuildkitProvisioner(org, "", DefaultBuildkitImage)
			machine, app, err := provisioner.EnsureBuilder(ctx, "iad", nil)

			require.False(t, deleted)
			if tc.successor {
				require.ErrorIs(t, err, ErrBuilderReplacement)
				require.False(t, created)

				return
			}
			if tc.wantCreated {
				require.NoError(t, err)
				require.True(t, created)
				require.Equal(t, "new-machine", machine.ID)
				require.NotEqual(t, "old-builder", app.Name)
				require.Len(t, launched.Config.Services, 1)
				require.Equal(t, buildkitGRPCPort, launched.Config.Services[0].InternalPort)
				require.Len(t, launched.Config.Mounts, 1)
				require.Equal(t, "/var/lib/buildkit", launched.Config.Mounts[0].Path)

				return
			}

			require.ErrorContains(t, err, "builder validation failed")
			require.False(t, created)
		})
	}
}

func TestEnsureBuilderMissingCreatedApp(t *testing.T) {
	client := NewMockFlapsClient(gomock.NewController(t))
	client.EXPECT().ListApps(gomock.Any(), gomock.Any()).Return(nil, nil)
	client.EXPECT().CreateApp(gomock.Any(), gomock.Any()).Return(nil, nil)
	ctx := flapsutil.NewContextWithClient(testingContext(t), client)
	p := NewProvisionerUiexOrg(&uiex.Organization{Slug: "org", InternalNumericID: 7})

	machine, app, err := p.EnsureBuilder(ctx, "iad", nil)
	require.ErrorIs(t, err, ErrBuilderIdentity)
	require.Nil(t, machine)
	require.Nil(t, app)
}

func TestCreateBuilder(t *testing.T) {
	synctest.Test(t, testCreateBuilder)
}

func testCreateBuilder(t *testing.T) {
	ctx := testingContext(t)
	assertOrg := authtest.Organization(t, 7)
	org := &uiex.Organization{
		Slug: "bigorg", InternalNumericID: 7,
	}
	p := NewProvisionerUiexOrg(org)

	var createAppErr error
	allocateIPAddressShouldFail := false
	apiClient := mock.Client{}

	var waitForAppErr error
	deleted := 0
	var launchErr error
	launchAttempts := 0
	var launched *fly.MachineConfig
	var volumeGuest *fly.MachineGuest

	createVolumeShouldFail := false
	maxCreateVolumeAttempts := 3
	createVolumeAttempts := 0

	builder := flaps.App{Name: "builder", ID: "created", Organization: flaps.AppOrganizationInfo{InternalNumericID: 7}}
	current := builder
	flapsClient := mock.FlapsClient{
		CreateAppFunc: func(ctx context.Context, req flaps.CreateAppRequest) (*flaps.App, error) {
			assertOrg(ctx)
			if createAppErr != nil {
				return nil, createAppErr
			}

			require.Equal(t, builder.Name, req.Name)

			return &builder, nil
		},
		GetAppFunc: func(ctx context.Context, name string) (*flaps.App, error) {
			assertOrg(ctx)
			require.Equal(t, builder.Name, name)

			return &current, nil
		},
		AssignIPFunc: func(ctx context.Context, appName string, req flaps.AssignIPRequest) (*flaps.AssignIPResponse, error) {
			assertOrg(ctx)
			if allocateIPAddressShouldFail {
				return nil, errors.New("allocate ip address failed")
			}

			return &flaps.AssignIPResponse{}, nil
		},
		WaitForAppFunc: func(ctx context.Context, name string) error {
			return waitForAppErr
		},
		DeleteAppFunc: func(ctx context.Context, name string) error {
			assertOrg(ctx)
			require.Equal(t, "builder", name)
			deleted++

			return nil
		},
		CreateVolumeFunc: func(ctx context.Context, appName string, req fly.CreateVolumeRequest) (*fly.Volume, error) {
			assertOrg(ctx)
			volumeGuest = req.ComputeRequirements
			if createVolumeShouldFail {
				createVolumeAttempts += 1

				if createVolumeAttempts < maxCreateVolumeAttempts {
					return nil, &flaps.FlapsError{
						ResponseStatusCode: 500,
						ResponseBody:       []byte("internal server error"),
					}
				}
			}

			return &fly.Volume{
				ID: "bigvolume",
			}, nil
		},
		DeleteVolumeFunc: func(ctx context.Context, appName, volumeId string) (*fly.Volume, error) {
			return nil, nil
		},
		LaunchFunc: func(ctx context.Context, appName string, input fly.LaunchMachineInput) (*fly.Machine, error) {
			assertOrg(ctx)
			launched = input.Config
			launchAttempts++
			if launchAttempts == 1 && launchErr != nil {
				return nil, launchErr
			}

			return &fly.Machine{
				ID:    "bigmachine",
				State: "started",
			}, nil
		},
		WaitFunc: func(ctx context.Context, appName string, machineID string, waitOpts ...flaps.WaitOption) (err error) {
			time.Sleep(1 * time.Second)

			return nil
		},
	}
	ctx = flyutil.NewContextWithClient(ctx, &apiClient)
	ctx = flapsutil.NewContextWithClient(ctx, &flapsClient)

	app, machine, err := p.createBuilder(ctx, "ord", "builder", nil)
	assert.NoError(t, err)
	assert.Equal(t, "bigmachine", machine.ID)
	assert.Equal(t, app.Name, "builder")
	require.Len(t, launched.Services, 1)
	service := launched.Services[0]
	require.Equal(t, 8080, service.InternalPort)
	require.Len(t, service.Ports, 2)
	assert.Equal(t, 80, *service.Ports[0].Port)
	assert.Equal(t, []string{"http"}, service.Ports[0].Handlers)
	assert.True(t, service.Ports[0].ForceHTTPS)
	assert.Equal(t, 443, *service.Ports[1].Port)
	assert.Equal(t, []string{"tls"}, service.Ports[1].Handlers)
	require.NotNil(t, service.Ports[1].TLSOptions)
	assert.Equal(t, []string{"http/1.1"}, service.Ports[1].TLSOptions.ALPN)
	assert.Nil(t, service.Ports[1].HTTPOptions)

	for _, tc := range []struct {
		name                  string
		trial, paid, buildkit bool
		cpus, memory          int
	}{
		{"trial classic", true, true, false, 4, 4096},
		{"trial buildkit", true, false, true, 2, 4096},
		{"trial buildkit on paid plan", true, true, true, 2, 4096},
		{"paid buildkit", false, true, true, 8, 8192},
		{"unpaid buildkit", false, false, true, 4, 4096},
	} {
		builderOrg := *org
		builderOrg.PaidPlan = tc.paid
		if tc.trial {
			builderOrg.BillingStatus = uiex.BillingStatusTrialActive
		}
		provisioner := NewProvisionerUiexOrg(&builderOrg)
		if tc.buildkit {
			provisioner = NewBuildkitProvisioner(&builderOrg, "", DefaultBuildkitImage)
		}
		_, _, err := provisioner.createBuilder(ctx, "ord", "builder", nil)
		require.NoError(t, err)
		want := &fly.MachineGuest{CPUKind: "shared", CPUs: tc.cpus, MemoryMB: tc.memory}
		assert.Equal(t, want, volumeGuest, tc.name)
		assert.Equal(t, want, launched.Guest, tc.name)
	}

	p.buildkitImage = DefaultBuildkitImage
	_, _, err = p.createBuilder(ctx, "ord", "builder", nil)
	require.NoError(t, err)
	require.Len(t, launched.Services, 1)
	assert.Equal(t, 1234, launched.Services[0].InternalPort)
	assert.Empty(t, launched.Services[0].Ports[0].Handlers)
	p.buildkitImage = ""

	createAppErr = errors.New("create app failed")
	_, _, err = p.createBuilder(ctx, "ord", "builder", nil)
	assert.Error(t, err)

	createAppErr = &flaps.FlapsError{OriginalError: errors.New("unauthorized"), ResponseStatusCode: http.StatusForbidden}
	_, _, err = p.createBuilder(ctx, "ord", "builder", nil)
	require.ErrorIs(t, err, createAppErr)
	hint := flyerr.GetErrorSuggestion(err)
	require.Contains(t, hint, `"builder" (remote builder) in organization "bigorg"`)
	require.NotContains(t, hint, "cannot create another app")

	createAppErr = nil
	allocateIPAddressShouldFail = true
	_, _, err = p.createBuilder(ctx, "ord", "builder", nil)
	assert.Error(t, err)

	allocateIPAddressShouldFail = false
	waitForAppErr = errors.New("wait for app failed")
	_, _, err = p.createBuilder(ctx, "ord", "builder", nil)
	require.ErrorIs(t, err, waitForAppErr)
	require.Empty(t, flyerr.GetErrorSuggestion(err))

	before := deleted
	waitForAppErr = &flaps.FlapsError{OriginalError: errors.New("unauthorized"), ResponseStatusCode: http.StatusForbidden}
	_, _, err = p.createBuilder(ctx, "ord", "builder", nil)
	require.ErrorIs(t, err, waitForAppErr)
	require.Equal(t, before+1, deleted)
	require.Contains(t, flyerr.GetErrorSuggestion(err), `"builder" (remote builder)`)

	current.ID = "reused"
	_, _, err = p.createBuilder(ctx, "ord", "builder", nil)
	require.ErrorIs(t, err, waitForAppErr)
	require.ErrorIs(t, err, ErrBuilderIdentity)
	require.Equal(t, before+1, deleted)
	require.Contains(t, flyerr.GetErrorSuggestion(err), `"builder" (remote builder)`)
	current = builder

	waitForAppErr = nil
	createVolumeShouldFail = true
	_, _, err = p.createBuilder(ctx, "ord", "builder", nil)
	assert.NoError(t, err)

	createVolumeAttempts = 0
	maxCreateVolumeAttempts = 7
	_, _, err = p.createBuilder(ctx, "ord", "builder", nil)
	assert.Error(t, err)

	createVolumeShouldFail = false
	// Ensure a rejected launch can reuse the new volume once it becomes visible.
	launchAttempts = 0
	launchErr = fmt.Errorf("failed to launch VM: %w", &flaps.FlapsError{
		ResponseStatusCode: http.StatusNotFound, OriginalError: errors.New("volume not found"),
	})
	before = deleted
	_, _, err = p.createBuilder(ctx, "ord", "builder", nil)
	require.NoError(t, err)
	require.Equal(t, 2, launchAttempts)
	require.Equal(t, before, deleted)
	require.Equal(t, "bigvolume", launched.Mounts[0].Volume)

	// Ensure an ambiguous failure never replays the launch.
	launchAttempts = 0
	launchErr = errors.New("connection reset")
	_, _, err = p.createBuilder(ctx, "ord", "builder", nil)
	require.ErrorIs(t, err, launchErr)
	require.Equal(t, 1, launchAttempts)
}

func TestStartOrRestartBuilderMachine(t *testing.T) {
	t.Parallel()
	ctx := testingContext(t)

	couldNotReserveResources := false
	started := false
	flapsClient := mock.FlapsClient{
		StartFunc: func(ctx context.Context, appName, machineID string, nonce string) (*fly.MachineStartResponse, error) {
			started = true

			return nil, nil
		},
		RestartFunc: func(ctx context.Context, appName string, input fly.RestartMachineInput, nonce string) error {
			if couldNotReserveResources {
				return &flaps.FlapsError{
					OriginalError: fmt.Errorf("failed to restart VM xyzabc: unknown: could not reserve resource for machine: insufficient memory available to fulfill request"),
				}
			}

			return nil
		},
		WaitFunc: func(ctx context.Context, appName string, machineID string, waitOpts ...flaps.WaitOption) (err error) {
			return nil
		},
	}

	ctx = flapsutil.NewContextWithClient(ctx, &flapsClient)
	err := startOrRestartBuilderMachine(ctx, "", &fly.Machine{ID: "bigmachine"})
	assert.NoError(t, err)
	err = startOrRestartBuilderMachine(ctx, "", &fly.Machine{ID: "bigmachine", State: "stopped"})
	assert.NoError(t, err)
	assert.True(t, started)

	couldNotReserveResources = true
	err = startOrRestartBuilderMachine(ctx, "", &fly.Machine{ID: "bigmachine"})
	assert.Error(t, err)
	assert.ErrorIs(t, err, ShouldReplaceBuilderMachine)
}
