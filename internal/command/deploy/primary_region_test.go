package deploy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command/deploycontext"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

var deprecatedRegions = &flaps.RegionData{Regions: []fly.Region{{Code: "xyz", Deprecated: true}, {Code: "ord"}}}

func TestDeprecatedRegionCreates(t *testing.T) {
	const message = "Region xyz is deprecated and cannot have new resources provisioned. Please consider using an alternate region such as iad"
	for _, tc := range []struct {
		name       string
		cfg        appconfig.Config
		updateOnly bool
		want       []string
	}{
		{"new group", appconfig.Config{}, false, []string{"regions", "ips", "release", "running", "app:xyz", "failed"}},
		{"release command", appconfig.Config{Deploy: &appconfig.Deploy{ReleaseCommand: "true"}}, true, []string{"regions", "ips", "release", "running", "fly_app_release_command:xyz", "failed"}},
		{"seed volume", appconfig.Config{Mounts: []appconfig.Mount{{Source: "data", Destination: "/data"}}}, true, []string{"regions", "ips", "volume:xyz"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ios, _, out, stderr := iostreams.Test()
			ctx := iostreams.NewContext(t.Context(), ios)
			ctx = flagctx.NewContext(ctx, New().Flags())
			ctx = config.NewContext(ctx, &config.Config{})
			refusal := &flaps.FlapsError{ResponseStatusCode: http.StatusBadRequest, OriginalError: errors.New(message)}
			var calls []string
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				ListFlyAppsMachinesFunc: func(context.Context, string) ([]*fly.Machine, *fly.Machine, error) { return nil, nil, nil },
				ListActiveFunc:          func(context.Context, string) ([]*fly.Machine, error) { return nil, nil },
				GetVolumesFunc:          func(context.Context, string) ([]fly.Volume, error) { return nil, nil },
				GetRegionsFunc: func(context.Context) (*flaps.RegionData, error) {
					calls = append(calls, "regions")
					return deprecatedRegions, nil
				},
				GetIPAssignmentsFunc: func(context.Context, string) (*flaps.ListIPAssignmentsResponse, error) {
					calls = append(calls, "ips")
					return &flaps.ListIPAssignmentsResponse{IPs: []flaps.IPAssignment{{IP: "::1"}}}, nil
				},
				CreateVolumeFunc: func(_ context.Context, _ string, in fly.CreateVolumeRequest) (*fly.Volume, error) {
					calls = append(calls, "volume:"+in.Region)
					return nil, refusal
				},
				LaunchFunc: func(_ context.Context, _ string, in fly.LaunchMachineInput) (*fly.Machine, error) {
					calls = append(calls, in.Config.ProcessGroup()+":"+in.Region)
					return nil, fmt.Errorf("launch: %w", refusal)
				},
				GetAppFunc: func(context.Context, string) (*flaps.App, error) { return nil, errors.New("no log stream") },
			})
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
				CreateReleaseFunc: func(context.Context, uiex.CreateReleaseRequest) (*uiex.Release, error) {
					calls = append(calls, "release")
					return &uiex.Release{}, nil
				},
				UpdateReleaseFunc: func(_ context.Context, _, status string, _ any) (*uiex.Release, error) {
					calls = append(calls, status)
					return &uiex.Release{}, nil
				},
			})
			tc.cfg.AppName = "sample"
			tc.cfg.PrimaryRegion = "ord"
			tc.cfg.HTTPService = &appconfig.HTTPService{InternalPort: 8080}
			md, err := NewMachineDeployment(appconfig.WithConfig(ctx, &tc.cfg), MachineDeploymentArgs{
				App: &flaps.App{Name: "sample"}, DeploymentImage: "example", PrimaryRegionFlag: "xyz", UpdateOnly: tc.updateOnly,
			})
			if err == nil {
				err = md.DeployMachinesApp(ctx)
			}
			require.ErrorIs(t, err, refusal)
			require.ErrorContains(t, err, "such as iad")
			require.Equal(t, tc.want, calls)
			require.Contains(t, stderr.String(), "xyz is deprecated")
			require.NotContains(t, out.String(), "Warning: Primary region")
			hint := flyerr.GetErrorSuggestion(err)
			require.Contains(t, hint, "fly platform regions")
			require.Contains(t, hint, "primary_region")
			require.Contains(t, hint, "fly deploy --primary-region")
		})
	}
}

func TestDeployPrimaryRegion(t *testing.T) {
	app := testProcessGroupMachine("one", "ord", map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "app"})
	for _, tc := range []struct {
		name      string
		configure func(*machineDeployment)
		lookup    bool
	}{
		{"in-place update", func(*machineDeployment) {}, false},
		{"skipped release", func(md *machineDeployment) {
			md.appConfig.Deploy = &appconfig.Deploy{ReleaseCommand: "true"}
			md.skipReleaseCommand = true
		}, false},
		{"canary", func(md *machineDeployment) { md.strategy = "canary" }, true},
		{"restart", func(md *machineDeployment) { md.strategy = "canary"; md.restartOnly = true }, false},
		{"new worker", func(md *machineDeployment) {
			md.appConfig.Processes = map[string]string{"app": "web", "worker": "work"}
		}, true},
		{"update only", func(md *machineDeployment) {
			md.appConfig.Processes = map[string]string{"app": "web", "worker": "work"}
			md.updateOnly = true
		}, false},
		{"local resource", func(md *machineDeployment) { md.strategy = "canary"; md.appConfig.PrimaryRegion = "ord" }, false},
		{"bluegreen inventory already read", func(md *machineDeployment) {
			md.strategy = "bluegreen"
			md.appConfig.Processes = map[string]string{"app": "web", "worker": "work"}
			md.inventoryRegions = deprecatedRegions
		}, false},
		{"placement expression", func(md *machineDeployment) { md.strategy = "canary"; md.appConfig.PrimaryRegion = "xyz,ord" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			md := testMachineDeploymentForSetMachines(t, "rolling", []*fly.Machine{app}, nil)
			md.appConfig.PrimaryRegion = "xyz"
			require.NoError(t, md.setMachinesForDeployment(t.Context()))
			tc.configure(md)
			reads := 0
			md.flapsClient.(*mock.FlapsClient).GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) {
				reads++
				return deprecatedRegions, nil
			}
			require.NoError(t, md.checkPrimaryRegion(t.Context()))
			require.Equal(t, tc.lookup, reads > 0)
		})
	}
}

func TestDeployRegionAdvice(t *testing.T) {
	const message = "Region xyz is deprecated and cannot have new resources provisioned. Please use an alternative region (see `fly platform regions`)."
	cmd := New()
	require.NoError(t, cmd.ParseFlags([]string{"--from-manifest", "deploy.json"}))
	ctx := flagctx.NewContext(t.Context(), cmd.Flags())
	refusal := &flaps.FlapsError{ResponseStatusCode: 400, OriginalError: errors.New(message)}
	require.Contains(t, flyerr.GetErrorSuggestion(withRegionAdvice(ctx, refusal)), "Regenerate")
	for _, err := range []error{
		errors.New(message),
		&flaps.FlapsError{ResponseStatusCode: 500, OriginalError: errors.New(message)},
		&flaps.FlapsError{ResponseStatusCode: 400, OriginalError: errors.New("insufficient capacity")},
	} {
		require.Same(t, err, withRegionAdvice(ctx, err))
	}
	require.Same(t, refusal, withRegionAdvice(context.WithValue(ctx, deploycontext.IsFirstLaunchKey, true), refusal))
}

func TestDeprecatedRegionGroupChange(t *testing.T) {
	old := testProcessGroupMachine("existing", "xyz", map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "old"})
	md := testMachineDeploymentForSetMachines(t, "rolling", []*fly.Machine{old}, nil)
	md.appConfig.PrimaryRegion = "xyz"
	client := md.flapsClient.(*mock.FlapsClient)
	client.GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) { return deprecatedRegions, nil }
	ctx := flagctx.NewContext(iostreams.NewContext(t.Context(), md.io), New().Flags())
	ctx = flapsutil.NewContextWithClient(ctx, client)
	ctx = appconfig.WithConfig(ctx, md.appConfig)
	md.appConfig.HTTPService = nil
	releases := 0
	ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{CreateReleaseFunc: func(context.Context, uiex.CreateReleaseRequest) (*uiex.Release, error) {
		releases++
		return &uiex.Release{}, nil
	}})
	args := MachineDeploymentArgs{App: md.app, DeploymentImage: "example"}
	_, err := NewMachineDeployment(ctx, args)
	require.ErrorContains(t, err, "remove existing Machines")
	require.Contains(t, flyerr.GetErrorSuggestion(err), "old process groups")
	require.Zero(t, releases)

	// Only adding the new group leaves the previous Machine in place.
	args.ProcessGroups = map[string]bool{"app": true}
	_, err = NewMachineDeployment(ctx, args)
	require.NoError(t, err)
	require.Equal(t, 1, releases)
}

func TestDeprecatedRegionSurvivingResources(t *testing.T) {
	for _, tc := range []string{"excluded Machine", "mounted volume", "unattached volume"} {
		t.Run(tc, func(t *testing.T) {
			old := testProcessGroupMachine("old", "xyz", map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "old"})
			machines := []*fly.Machine{old}
			switch tc {
			case "excluded Machine":
				machines = append(machines, testProcessGroupMachine("keep", "xyz", map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "db"}))
			case "mounted volume":
				old.Config.Mounts = []fly.MachineMount{{Volume: "vol_keep", Name: "data", Path: "/data"}}
			}
			md := testMachineDeploymentForSetMachines(t, "rolling", machines, nil)
			md.excludeMachines = map[string]bool{"keep": true}
			md.appConfig.PrimaryRegion = "xyz"
			md.flapsClient.(*mock.FlapsClient).GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) { return deprecatedRegions, nil }
			require.NoError(t, md.setMachinesForDeployment(t.Context()))
			if tc == "unattached volume" {
				md.appConfig.Mounts = []appconfig.Mount{{Source: "data", Destination: "/data"}}
				md.flapsClient.(*mock.FlapsClient).GetVolumesFunc = func(context.Context, string) ([]fly.Volume, error) {
					return []fly.Volume{{Name: "data", Region: "xyz", State: "created", HostStatus: "ok"}}, nil
				}
				require.NoError(t, md.setVolumes(t.Context()))
			}
			diff := md.resolveProcessGroupChanges()
			require.Len(t, diff.machinesToRemove, 1)
			require.True(t, diff.groupsNeedingMachines["app"])
			require.NoError(t, md.checkPrimaryRegion(t.Context()))
		})
	}
}

func TestDeprecatedRegionLookupFailure(t *testing.T) {
	md := testMachineDeploymentForSetMachines(t, "rolling", nil, nil)
	md.appConfig.PrimaryRegion = "xyz"
	require.NoError(t, md.setMachinesForDeployment(t.Context()))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	md.flapsClient.(*mock.FlapsClient).GetRegionsFunc = func(lookup context.Context) (*flaps.RegionData, error) {
		_, bounded := lookup.Deadline()
		require.True(t, bounded)
		return nil, context.DeadlineExceeded
	}
	require.NoError(t, md.checkPrimaryRegion(ctx))
	md.flapsClient.(*mock.FlapsClient).GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) {
		cancel()
		return nil, context.Canceled
	}
	require.ErrorIs(t, md.checkPrimaryRegion(ctx), context.Canceled)
}
