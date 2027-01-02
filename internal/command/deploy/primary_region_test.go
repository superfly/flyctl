package deploy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/build/imgsrc"
	"github.com/superfly/flyctl/internal/command/deploycontext"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

var deprecatedRegions = &flaps.RegionData{Regions: []fly.Region{{Code: "xyz", Deprecated: true}, {Code: "ord"}}}

func TestFilteredStagedGroup(t *testing.T) {
	for _, kind := range []string{"only", "exclude", "group", "region", "active", "untagged", "restart", "first launch"} {
		t.Run(kind, func(t *testing.T) {
			old, next := testFlyLaunchMachine("old"), testFlyLaunchMachine("staged")
			old.Region, next.Region = "ord", "xyz"
			old.Config.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup] = "old"
			next.Config.Metadata[stagedGroupKey] = old.ID
			next.State, next.Cordoned = fly.MachineStateStopped, true
			md := testMachineDeploymentForSetMachines(t, "rolling", []*fly.Machine{old, next}, nil)
			md.appConfig.PrimaryRegion = "xyz"
			ctx := t.Context()
			switch kind {
			case "only":
				md.onlyMachines = map[string]bool{old.ID: true}
			case "group":
				md.processGroups = map[string]bool{"old": true}
			case "region":
				md.onlyRegions = map[string]bool{"ord": true}
			default:
				md.excludeMachines = map[string]bool{next.ID: true}
			}
			switch kind {
			case "active":
				next.Cordoned = false
			case "untagged":
				delete(next.Config.Metadata, stagedGroupKey)
			case "restart":
				md.restartOnly = true
			case "first launch":
				ctx = context.WithValue(ctx, deploycontext.IsFirstLaunchKey, true)
			}
			require.NoError(t, md.setMachinesForDeployment(ctx))
			require.Len(t, md.machineSet.GetMachines(), 1)
			err := md.checkPrimaryRegion(ctx)
			switch kind {
			case "active", "untagged", "restart", "first launch":
				require.NoError(t, err)
			default:
				require.ErrorContains(t, err, "staged to replace old")
				require.Contains(t, flyerr.GetErrorSuggestion(err), "fly machine status")
			}
		})
	}
}

func TestFilteredStageScope(t *testing.T) {
	for _, kind := range []string{"web only", "update only", "missing original", "fallback inventory"} {
		t.Run(kind, func(t *testing.T) {
			web, staged := testFlyLaunchMachine("web"), testFlyLaunchMachine("next")
			web.Config.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup] = "web"
			staged.Config.Metadata[stagedGroupKey] = "gone"
			staged.Region, staged.Cordoned, staged.State = "xyz", true, fly.MachineStateStopped
			listed := []*fly.Machine{web, staged}
			if kind == "fallback inventory" {
				listed = nil
			}
			md := testMachineDeploymentForSetMachines(t, "rolling", listed, []*fly.Machine{staged})
			md.appConfig.PrimaryRegion = "xyz"
			md.appConfig.Processes = map[string]string{"web": "serve", "app": "work"}
			md.onlyMachines = map[string]bool{"web": true}
			md.volumeRegions = map[string]bool{"xyz": true}
			if kind == "web only" {
				md.processGroups = map[string]bool{"web": true}
			}
			md.updateOnly = kind == "update only"
			require.NoError(t, md.setMachinesForDeployment(t.Context()))
			err := md.checkPrimaryRegion(t.Context())
			if kind == "web only" || kind == "update only" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "staged to replace gone")
			}
			require.NotContains(t, md.retainedMachines, staged.ID)
		})
	}
}

func TestDeprecatedRegionGroupRemoval(t *testing.T) {
	for _, kind := range []string{"gone", "kept", "through launch", "busy", "unknown", "moved", "changed", "expired", "interrupted", "volume gone", "open", "newly deprecated"} {
		t.Run(kind, func(t *testing.T) {
			old, peer := testFlyLaunchMachine("old"), testFlyLaunchMachine("web")
			old.Region, peer.Region = "xyz", "xyz"
			old.Config.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup] = "old"
			peer.Config.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup] = "web"
			peer.State = fly.MachineStateStopped
			peer.HostStatus, peer.Version = fly.HostStatusOk, "v1"
			md := testMachineDeploymentForSetMachines(t, "rolling", []*fly.Machine{old, peer}, nil)
			md.img = "example"
			md.appConfig.HTTPService = nil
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
			held, deletes, releases := false, 0, 0
			busy := &flaps.FlapsError{ResponseStatusCode: http.StatusConflict, OriginalError: errors.New("already leased")}
			client.RefreshLeaseFunc = func(_ context.Context, _, id string, ttl *int, nonce string) (*fly.MachineLease, error) {
				require.Equal(t, peer.ID, id)
				require.Empty(t, nonce)
				if kind == "busy" {
					return nil, busy
				}
				held = true
				expiry := time.Now().Add(time.Duration(*ttl) * time.Second)
				if kind == "expired" {
					expiry = time.Now()
				}

				return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Version: "v1", Nonce: "ours", ExpiresAt: expiry.Unix()}}, nil
			}
			client.ReleaseLeaseFunc = func(c context.Context, _, id, nonce string) error {
				require.NoError(t, c.Err())
				require.Equal(t, peer.ID, id)
				require.Equal(t, "ours", nonce)
				require.True(t, held)
				held = false
				releases++

				return nil
			}
			client.GetFunc = func(_ context.Context, _, id string) (*fly.Machine, error) {
				require.Equal(t, peer.ID, id)
				switch kind {
				case "gone":
					return nil, flaps.ErrFlapsNotFound
				case "unknown":
					peer.HostStatus = fly.HostStatusUnknown
				case "moved":
					peer.Region = "ord"
				case "changed":
					peer.Version = "v2"
				case "interrupted":
					peer.Cordoned = true
					peer.Config.Metadata[stagedGroupKey] = old.ID
				}

				return peer, nil
			}
			stopped := errors.New("stop at first delete")
			launchErr := errors.New("stop at first launch")
			client.LaunchFunc = func(context.Context, string, fly.LaunchMachineInput) (*fly.Machine, error) {
				require.True(t, held, "the peer must survive until the new group is admitted")

				return nil, launchErr
			}
			client.DestroyFunc = func(c context.Context, _ string, in fly.RemoveMachineInput, nonce string) error {
				deletes++
				require.Equal(t, old.ID, in.ID)
				require.Empty(t, nonce)
				if kind != "open" {
					_, bounded := c.Deadline()
					require.True(t, held, "a competing removal could delete the last peer")
					require.True(t, bounded)
				}
				if kind == "through launch" {
					return nil
				}

				return stopped
			}
			if kind == "volume gone" {
				md.volumeRegions = map[string]bool{"xyz": true}
			}
			if kind == "newly deprecated" {
				md.inventoryRegions = &flaps.RegionData{Regions: []fly.Region{{Code: "xyz"}}}
			}
			require.NoError(t, md.setMachinesForDeployment(ctx))
			require.NoError(t, md.checkPrimaryRegion(ctx))
			err := md.deployMachinesApp(ctx)
			require.False(t, held)
			switch kind {
			case "kept", "through launch", "gone", "moved", "changed", "expired", "unknown", "interrupted":
				require.Equal(t, 1, releases)
			default:
				require.Zero(t, releases)
			}
			switch kind {
			case "kept", "open":
				require.Equal(t, 1, deletes)
				require.ErrorIs(t, err, stopped)
			case "through launch":
				require.Equal(t, 1, deletes)
				require.ErrorIs(t, err, launchErr)
			case "interrupted":
				require.Zero(t, deletes)
				require.ErrorContains(t, err, "staged to replace old")
				require.Contains(t, flyerr.GetErrorSuggestion(err), "fly machine status")
			default:
				require.Zero(t, deletes)
				require.ErrorContains(t, err, "deprecated region xyz")
				require.Contains(t, flyerr.GetErrorSuggestion(err), "fly platform regions")
				if kind == "busy" {
					require.ErrorIs(t, err, busy)
				}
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
	for _, key := range []string{"CI", "GITHUB_ACTIONS", "CONTINUOUS_INTEGRATION", "BUILD_NUMBER", "RUN_ID"} {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}
	const registry = "registry.example.test:5443"
	previous := viper.Get(flyctl.ConfigRegistryHost)
	t.Cleanup(func() { viper.Set(flyctl.ConfigRegistryHost, previous) })
	viper.Set(flyctl.ConfigRegistryHost, registry)
	const repo = registry + "/sample"
	tag := imgsrc.NewDeploymentTag("sample", "")
	digest := "sha256:" + strings.Repeat("a", 64)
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
		{"second volume", appconfig.Config{
			Processes: map[string]string{"app": "serve", "worker": "work"},
			Mounts:    []appconfig.Mount{{Source: "data", Destination: "/data", Processes: []string{"app", "worker"}}},
		}, true, []string{"regions", "ips", "volume:xyz", "volume:xyz"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ios, _, out, stderr := iostreams.Test()
			ctx := iostreams.NewContext(t.Context(), ios)
			ctx = flagctx.NewContext(ctx, New().Flags())
			ctx = config.NewContext(ctx, &config.Config{})
			refusal := &flaps.FlapsError{ResponseStatusCode: http.StatusBadRequest, OriginalError: errors.New(message)}
			var calls []string
			createdVolume := false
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
					if tc.name == "second volume" && !createdVolume {
						createdVolume = true
						return &fly.Volume{}, nil
					}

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
			tc.cfg.HTTPService = &appconfig.HTTPService{InternalPort: 8080, Processes: []string{"app"}}
			md, err := NewMachineDeployment(appconfig.WithConfig(ctx, &tc.cfg), MachineDeploymentArgs{
				App: &flaps.App{Name: "sample"}, DeploymentImage: tag, ImagePin: tag + "@" + digest,
				PrimaryRegionFlag: "xyz", UpdateOnly: tc.updateOnly,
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
			if tc.name == "seed volume" {
				require.Contains(t, hint, "`--image "+repo+"@"+digest+"`")
				require.NotContains(t, hint, tag)
			} else {
				require.NotContains(t, hint, "--image")
			}
		})
	}

	// Even a tag that looks like a fresh build can come from a manifest
	// or a local Docker image selected by --image or fly.toml.
	for _, name := range []string{
		"no pin", "other app", "other registry", "bracketed host", "invalid tag", "custom label", "image flag",
		"configured image", "Compose", "manifest", "CI", "cancelled",
	} {
		t.Run(name, func(t *testing.T) {
			flags := New().Flags()
			ctx, cancel := context.WithCancel(flagctx.NewContext(t.Context(), flags))
			defer cancel()
			md := machineDeployment{
				app: &flaps.App{Name: "sample"}, appConfig: &appconfig.Config{AppName: "sample"},
				img: tag, imgPin: tag + "@" + digest,
			}
			require.NotEmpty(t, md.seedVolumeImageAdvice(ctx))
			switch name {
			case "no pin":
				md.imgPin = ""
			case "other app":
				md.app.Name = "other"
			case "other registry":
				md.img = strings.Replace(tag, registry, "registry.fly.io", 1)
				md.imgPin = md.img + "@" + digest
			case "bracketed host":
				viper.Set(flyctl.ConfigRegistryHost, "[::1]:5000")
				t.Cleanup(func() { viper.Set(flyctl.ConfigRegistryHost, registry) })
				md.img = imgsrc.NewDeploymentTag("sample", "")
				md.imgPin = md.img + "@" + digest
			case "invalid tag":
				md.img = repo + ":deployment-custom"
				md.imgPin = md.img + "@" + digest
			case "custom label":
				require.NoError(t, flags.Set("image-label", strings.TrimPrefix(tag, repo+":")))
			case "image flag":
				require.NoError(t, flags.Set("image", "local:latest"))
			case "configured image":
				md.appConfig.Build = &appconfig.Build{Image: "local:latest"}
			case "Compose":
				md.appConfig.Build = &appconfig.Build{Compose: &appconfig.BuildCompose{}}
			case "manifest":
				require.NoError(t, flags.Set("from-manifest", "deploy.json"))
			case "CI":
				t.Setenv("CI", "true")
			case "cancelled":
				cancel()
			}
			require.Empty(t, md.seedVolumeImageAdvice(ctx))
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

func TestSpotReplacementRegion(t *testing.T) {
	for _, kind := range []string{
		"last", "catalog unavailable", "also targeted", "busy", "spot", "moved", "staged",
		"peer", "delete failed", "launch failed", "cancel before delete", "cancel during delete",
	} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			old, peer := testFlyLaunchMachine("old"), testFlyLaunchMachine("peer")
			old.Region, old.Config.Spot = "xyz", &fly.MachineSpot{MaxPriceFraction: 0.5}
			peer.Region, peer.HostStatus, peer.Version = "xyz", fly.HostStatusOk, "v1"
			machines := []*fly.Machine{old, peer}
			if kind == "last" || kind == "catalog unavailable" {
				machines = machines[:1]
			}
			md := testMachineDeploymentForSetMachines(t, "rolling", machines, nil)
			md.appConfig.PrimaryRegion = "ord"
			md.inventoryRegions = &flaps.RegionData{Regions: []fly.Region{{Code: old.Region}}}
			if kind != "also targeted" {
				md.onlyMachines = map[string]bool{old.ID: true}
			}
			require.NoError(t, md.setMachinesForDeployment(ctx))
			client := md.flapsClient.(*mock.FlapsClient)
			client.GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) {
				if kind == "catalog unavailable" {
					return nil, errors.New("catalog offline")
				}
				return deprecatedRegions, nil
			}
			var calls []string
			client.RefreshLeaseFunc = func(_ context.Context, _, id string, ttl *int, nonce string) (*fly.MachineLease, error) {
				require.Equal(t, peer.ID, id)
				require.Empty(t, nonce)
				if kind == "busy" {
					return nil, errors.New("busy")
				}
				calls = append(calls, "lease")

				return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Version: "v1", Nonce: "held", ExpiresAt: time.Now().Unix() + int64(*ttl)}}, nil
			}
			client.GetFunc = func(context.Context, string, string) (*fly.Machine, error) {
				switch kind {
				case "spot":
					peer.Config.Spot = old.Config.Spot
				case "moved":
					peer.Region = "ord"
				case "staged":
					peer.Cordoned = true
					peer.Config.Metadata[flyctlBGLaunchIDMetadataKey] = "pending"
				case "cancel before delete":
					cancel()
				}

				return peer, nil
			}
			client.ReleaseLeaseFunc = func(c context.Context, _, id, nonce string) error {
				require.NoError(t, c.Err())
				if id == peer.ID {
					require.Equal(t, "held", nonce)
					calls = append(calls, "release")
				}

				return nil
			}
			client.DestroyFunc = func(_ context.Context, _ string, input fly.RemoveMachineInput, _ string) error {
				require.Equal(t, old.ID, input.ID)
				calls = append(calls, "delete")
				if kind == "delete failed" {
					return errors.New("delete rejected")
				}
				if kind == "cancel during delete" {
					cancel()
				}

				return nil
			}
			client.LaunchFunc = func(c context.Context, _ string, in fly.LaunchMachineInput) (*fly.Machine, error) {
				require.NoError(t, c.Err())
				require.False(t, in.SkipLaunch)
				calls = append(calls, "launch")
				if kind == "launch failed" {
					return nil, errors.New("launch rejected")
				}

				return &fly.Machine{ID: "new", Config: in.Config, LeaseNonce: "new-lease"}, nil
			}
			entry := &machineUpdateEntry{leasableMachine: md.machineSet.GetMachines()[0], launchInput: &fly.LaunchMachineInput{Config: old.Config, Region: old.Region}}
			err := md.updateMachineByReplace(ctx, entry)
			switch kind {
			case "peer", "launch failed", "cancel during delete":
				if kind == "launch failed" {
					require.ErrorContains(t, err, "launch rejected")
				} else {
					require.NoError(t, err)
				}
				require.Equal(t, []string{"lease", "delete", "launch", "release"}, calls)
			case "delete failed":
				require.ErrorContains(t, err, "delete rejected")
				require.Equal(t, []string{"lease", "delete", "release"}, calls)
			case "cancel before delete":
				require.ErrorIs(t, err, context.Canceled)
				require.Equal(t, []string{"lease", "release"}, calls)
			default:
				require.NotContains(t, calls, "delete")
				require.NotContains(t, calls, "launch")
				require.ErrorContains(t, err, "Spot Machine old")
				require.ErrorContains(t, err, old.Region)
				require.Contains(t, flyerr.GetErrorSuggestion(err), "--only-machines old --process-groups")
				if kind == "spot" || kind == "moved" || kind == "staged" {
					require.Equal(t, []string{"lease", "release"}, calls)
				}
			}
		})
	}
}

func TestRestartSpotMachineOnDisabledHost(t *testing.T) {
	for _, tc := range []struct{ state, region, want string }{
		{fly.MachineStateStarted, "xyz", "cannot safely replace Spot Machine old in xyz"},
		{fly.MachineStateStopped, "ord", "keep it stopped"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			old := testFlyLaunchMachine("old")
			old.State, old.Region, old.LeaseNonce = tc.state, tc.region, "held"
			old.Config.Spot = &fly.MachineSpot{MaxPriceFraction: 0.5}
			md := testMachineDeploymentForSetMachines(t, "rolling", []*fly.Machine{old}, nil)
			md.restartOnly = true
			md.maxUnavailable = 1
			md.leaseDelayBetween = time.Minute
			ctx := iostreams.NewContext(t.Context(), md.io)
			require.NoError(t, md.setMachinesForDeployment(ctx))

			client := md.flapsClient.(*mock.FlapsClient)
			client.GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) { return deprecatedRegions, nil }
			var calls []string
			client.UpdateFunc = func(context.Context, string, fly.LaunchMachineInput, string) (*fly.Machine, error) {
				calls = append(calls, "update")
				return nil, errors.New("deploys to this host are temporarily disabled")
			}
			client.DestroyFunc = func(context.Context, string, fly.RemoveMachineInput, string) error {
				calls = append(calls, "delete")
				return nil
			}
			client.LaunchFunc = func(context.Context, string, fly.LaunchMachineInput) (*fly.Machine, error) {
				calls = append(calls, "launch")
				return nil, errors.New("replacement refused")
			}
			client.ReleaseLeaseFunc = func(_ context.Context, _, id, _ string) error {
				calls = append(calls, "release "+id)
				return nil
			}

			err := md.restartMachinesApp(ctx)
			require.Equal(t, []string{"update", "release old"}, calls)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestSpotReplacementsShareRegionalPeer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer := testFlyLaunchMachine("peer")
		peer.Region, peer.Version, peer.HostStatus = "xyz", "v1", fly.HostStatusOk
		md := testMachineDeploymentForSetMachines(t, "immediate", nil, nil)
		md.retainMachineRegion(peer)
		client := md.flapsClient.(*mock.FlapsClient)
		client.GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) { return deprecatedRegions, nil }

		var calls []string
		var held bool
		client.RefreshLeaseFunc = func(_ context.Context, _, id string, ttl *int, nonce string) (*fly.MachineLease, error) {
			if held || id != peer.ID || nonce != "" {
				return nil, errors.New("unexpected lease request")
			}
			held = true
			calls = append(calls, "lease")

			return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: "held", Version: "v1", ExpiresAt: time.Now().Unix() + int64(*ttl)}}, nil
		}
		client.GetFunc = func(context.Context, string, string) (*fly.Machine, error) {
			calls = append(calls, "verify")

			return peer, nil
		}
		client.DestroyFunc = func(_ context.Context, _ string, in fly.RemoveMachineInput, _ string) error {
			calls = append(calls, "delete "+in.ID)

			return nil
		}
		launched := make(chan struct{})
		client.LaunchFunc = func(_ context.Context, _ string, in fly.LaunchMachineInput) (*fly.Machine, error) {
			<-launched
			calls = append(calls, "launch")

			return &fly.Machine{ID: "new-" + in.ID, Config: in.Config}, nil
		}
		finish := make(chan struct{})
		client.ReleaseLeaseFunc = func(_ context.Context, _, id, nonce string) error {
			if id != peer.ID || nonce != "held" {
				return errors.New("wrong peer lease")
			}
			<-finish
			calls = append(calls, "release")
			held = false

			return nil
		}
		replace := func(ctx context.Context, id string) <-chan error {
			target := testFlyLaunchMachine(id)
			target.Region, target.Config.Spot = peer.Region, &fly.MachineSpot{MaxPriceFraction: 0.5}
			e := &machineUpdateEntry{
				leasableMachine: machine.NewLeasableMachine(client, md.io, md.app.Name, target, false),
				launchInput:     &fly.LaunchMachineInput{ID: id, Config: target.Config, Region: target.Region},
			}
			done := make(chan error, 1)
			go func() { done <- md.updateMachineByReplace(ctx, e) }()
			synctest.Wait()

			return done
		}

		first := replace(t.Context(), "one")
		ctx, cancel := context.WithCancel(t.Context())
		canceled := replace(ctx, "canceled")
		cancel()
		close(launched)
		synctest.Wait()
		// A sibling must wait even after launch, until the peer is released.
		second := replace(t.Context(), "two")
		close(finish)
		require.NoError(t, <-first)
		require.NoError(t, <-second)
		require.ErrorIs(t, <-canceled, context.Canceled)
		require.Equal(t, []string{"lease", "verify", "delete one", "launch", "release", "lease", "verify", "delete two", "launch", "release"}, calls)
	})
}

func TestStoppedMachineToSpotReplacement(t *testing.T) {
	old := testFlyLaunchMachine("old")
	old.State, old.Region, old.HostStatus = fly.MachineStateStopped, "ord", fly.HostStatusOk
	old.Config.Mounts = []fly.MachineMount{{Name: "data", Volume: "vol-test", Path: "/data"}}
	md := testMachineDeploymentForSetMachines(t, "immediate", []*fly.Machine{old}, nil)
	md.appConfig.HTTPService = nil
	md.appConfig.MachineConfig = `{"spot":{"max_price_fraction":0.5}}`
	require.NoError(t, md.setMachinesForDeployment(t.Context()))
	input, err := md.launchInputForUpdate(old)
	require.NoError(t, err)
	require.True(t, input.RequiresReplacement)
	require.True(t, input.SkipLaunch)
	require.NotNil(t, input.Config.Spot)

	client := md.flapsClient.(*mock.FlapsClient)
	client.GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) { return deprecatedRegions, nil }
	client.DestroyFunc = func(context.Context, string, fly.RemoveMachineInput, string) error {
		return errors.New("unexpected delete")
	}
	entry := &machineUpdateEntry{leasableMachine: md.machineSet.GetMachines()[0], launchInput: input}
	require.ErrorContains(t, md.updateMachineByReplace(t.Context(), entry), "Spot Machines must start when created")
}
