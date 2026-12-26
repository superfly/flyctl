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

func TestDeprecatedRegionGroupRemoval(t *testing.T) {
	for _, kind := range []string{"gone", "kept", "volume gone", "open", "newly deprecated"} {
		t.Run(kind, func(t *testing.T) {
			old, peer := testFlyLaunchMachine("old"), testFlyLaunchMachine("web")
			old.Region, peer.Region = "xyz", "xyz"
			old.Config.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup] = "old"
			peer.Config.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup] = "web"
			peer.State = fly.MachineStateStopped
			md := testMachineDeploymentForSetMachines(t, "rolling", []*fly.Machine{old, peer}, nil)
			md.appConfig.PrimaryRegion = "xyz"
			md.excludeMachines = map[string]bool{peer.ID: true}

			if kind == "volume gone" || kind == "newly deprecated" {
				peer.Region = "ord"
			}
			client := md.flapsClient.(*mock.FlapsClient)
			ctx := flapsutil.NewContextWithClient(withQuietIOStreams(t.Context()), client)
			client.GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) {
				if kind == "open" {
					return &flaps.RegionData{Regions: []fly.Region{{Code: "xyz"}}}, nil
				}
				return deprecatedRegions, nil
			}
			client.GetVolumesFunc = func(context.Context, string) ([]fly.Volume, error) { return nil, nil }
			client.GetFunc = func(_ context.Context, _, id string) (*fly.Machine, error) {
				require.Equal(t, peer.ID, id)
				if kind == "kept" {
					return peer, nil
				}
				return nil, flaps.ErrFlapsNotFound
			}
			stopped := errors.New("stop at first delete")
			client.DestroyFunc = func(context.Context, string, fly.RemoveMachineInput, string) error { return stopped }
			if kind == "volume gone" {
				md.volumeRegions = map[string]bool{"xyz": true}
			}
			if kind == "newly deprecated" {
				md.inventoryRegions = &flaps.RegionData{Regions: []fly.Region{{Code: "xyz"}}}
			}
			require.NoError(t, md.setMachinesForDeployment(ctx))
			require.NoError(t, md.checkPrimaryRegion(ctx))
			err := md.deployMachinesApp(ctx)
			switch kind {

			case "gone", "volume gone", "newly deprecated":
				require.ErrorContains(t, err, "deprecated region xyz")
			default:
				require.ErrorIs(t, err, stopped)
			}
		})
	}
}

func TestDeprecatedRegionBlueGreen(t *testing.T) {
	refusal := &flaps.FlapsError{ResponseStatusCode: 400, OriginalError: errors.New("Region xyz is deprecated and cannot have new resources provisioned. Please use an alternative region (see `fly platform regions`).")}
	client := &mockFlapsClient{}
	posts := 0
	client.LaunchFunc = func(context.Context, string, fly.LaunchMachineInput) (*fly.Machine, error) {
		posts++
		return nil, refusal
	}
	bg := newBlueGreenStrategy(client, 1)
	bg.blueMachines[0].launchInput.Region = "xyz"
	err := bg.Deploy(t.Context())
	require.ErrorIs(t, err, ErrCreateGreenMachine)
	require.ErrorIs(t, err, refusal)
	require.NoError(t, bg.Rollback(t.Context(), err))
	require.Empty(t, client.destroyCalls)
	require.Equal(t, 1, posts)
	require.Contains(t, flyerr.GetErrorSuggestion(err), "fly platform regions")
	require.NotContains(t, flyerr.GetErrorSuggestion(err), "fly deploy --primary-region")
}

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
	client.GetVolumesFunc = func(context.Context, string) ([]fly.Volume, error) { return nil, nil }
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

	client.GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) {
		return &flaps.RegionData{Regions: []fly.Region{{Code: "ord"}}}, nil
	}
	_, err = NewMachineDeployment(ctx, args)
	require.ErrorContains(t, err, "could not verify")
	require.Zero(t, releases)

	// Only adding the new group leaves the previous Machine in place.
	client.GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) { return deprecatedRegions, nil }
	args.ProcessGroups = map[string]bool{"app": true}
	_, err = NewMachineDeployment(ctx, args)
	require.NoError(t, err)
	require.Equal(t, 1, releases)
}

func TestDeprecatedRegionKeptGroup(t *testing.T) {
	old := testProcessGroupMachine("old", "xyz", map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "old"})
	web := testFlyLaunchMachine("web")
	web.Region = "xyz"
	md := testMachineDeploymentForSetMachines(t, "rolling", []*fly.Machine{old, web}, nil)
	md.appConfig.PrimaryRegion = "xyz"
	md.appConfig.Processes = map[string]string{"app": "serve", "worker": "work"}
	client := md.flapsClient.(*mock.FlapsClient)
	client.GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) { return deprecatedRegions, nil }
	client.GetVolumesFunc = func(context.Context, string) ([]fly.Volume, error) { return nil, nil }
	require.NoError(t, md.setMachinesForDeployment(t.Context()))
	require.NoError(t, md.checkPrimaryRegion(t.Context()))

	web.Config.Metadata["fly_canary"] = "true"
	require.ErrorContains(t, md.checkPrimaryRegion(t.Context()), "remove existing Machines")
	delete(web.Config.Metadata, "fly_canary")
	web.Config.AutoDestroy = true
	require.ErrorContains(t, md.checkPrimaryRegion(t.Context()), "remove existing Machines")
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
			md.flapsClient.(*mock.FlapsClient).GetVolumesFunc = func(context.Context, string) ([]fly.Volume, error) {
				require.NotEqual(t, "excluded Machine", tc, "the excluded Machine is sufficient on its own")
				return []fly.Volume{{Name: "data", Region: "xyz", State: "created", HostStatus: "ok"}}, nil
			}
			require.NoError(t, md.setMachinesForDeployment(t.Context()))
			if tc == "unattached volume" {
				md.appConfig.Mounts = []appconfig.Mount{{Source: "data", Destination: "/data"}}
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
