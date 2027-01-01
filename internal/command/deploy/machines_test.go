package deploy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Khan/genqlient/graphql"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

func stabMachineDeployment(appConfig *appconfig.Config) (*machineDeployment, error) {
	md := &machineDeployment{
		app: &flaps.App{
			Name: "my-cool-app",
			Organization: flaps.AppOrganizationInfo{
				Slug: "my-org",
			},
		},
		img:        "super/balloon",
		appConfig:  appConfig,
		machineSet: machine.NewMachineSet(nil, nil, "", nil, true),
	}

	return md, nil
}

type volumeListFlapsClient struct {
	flapsutil.FlapsClient
	volumes        []fly.Volume
	createRequests []fly.CreateVolumeRequest
}

func (c *volumeListFlapsClient) GetVolumes(context.Context, string) ([]fly.Volume, error) {
	return c.volumes, nil
}

func (c *volumeListFlapsClient) CreateVolume(_ context.Context, _ string, request fly.CreateVolumeRequest) (*fly.Volume, error) {
	c.createRequests = append(c.createRequests, request)

	return &fly.Volume{Name: request.Name, Region: request.Region, State: "created", HostStatus: "ok"}, nil
}

func TestFractionalLeaseRetriesBeforeExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requested := 2900 * time.Millisecond
		duration := deploymentLeaseDuration(&requested)
		delay := deploymentLeaseRefreshDelay(duration)
		require.Equal(t, time.Second/3, delay)

		// The Machines API grants a two-second lease for this request.
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		calls := 0
		client := &mock.FlapsClient{
			RefreshLeaseFunc: func(ctx context.Context, _, _ string, ttl *int, _ string) (*fly.MachineLease, error) {
				assert.Equal(t, 2, *ttl)
				if calls == 0 {
					deadline, ok := ctx.Deadline()
					assert.True(t, ok)
					assert.Equal(t, time.Second, time.Until(deadline))
				}
				calls++
				<-ctx.Done()

				return nil, ctx.Err()
			},
		}
		ios, _, _, _ := iostreams.Test()
		lm := machine.NewLeasableMachine(client, ios, "app", &fly.Machine{ID: "m1", LeaseNonce: "held"}, false)
		lm.StartBackgroundLeaseRefresh(ctx, duration, delay)
		<-ctx.Done()
		synctest.Wait()
		require.GreaterOrEqual(t, calls, 2, "the first stalled refresh left no time to retry")
	})
}

func TestDeployImagePin(t *testing.T) {
	const tag = "registry.fly.io/my-app:deployment-01MD23"
	const digest = "sha256:f107dbfaa732063b31ee94aa728c4f5648a672259fd62bfaa245f9b7a53b5479"
	const pin = tag + "@" + digest
	pins := &map[string]string{tag: digest}
	md, err := stabMachineDeployment(&appconfig.Config{
		AppName: "my-cool-app",
		Deploy:  &appconfig.Deploy{ReleaseCommand: "migrate"},
	})
	require.NoError(t, err)
	md.img = tag
	md.imgPin = pin
	launch, err := md.launchInputForLaunch("", nil)
	require.NoError(t, err)
	orig := &fly.Machine{ID: "123", Config: launch.Config, HostStatus: fly.HostStatusOk, Region: "iad"}
	update, err := md.launchInputForUpdate(orig)
	require.NoError(t, err)
	release, err := md.launchInputForReleaseCommand(nil)
	require.NoError(t, err)
	check := &appconfig.ServiceMachineCheck{Command: []string{"true"}}
	testMachine, err := md.launchInputForTestMachine(check, orig)
	require.NoError(t, err)
	for _, in := range []*fly.LaunchMachineInput{launch, update, release, testMachine} {
		require.Equal(t, tag, in.Config.Image)
		require.Equal(t, pins, in.ImagePins)
	}
	check.Image = "another:check"
	testMachine, err = md.launchInputForTestMachine(check, orig)
	require.NoError(t, err)
	require.Equal(t, check.Image, testMachine.Config.Image)
	require.Empty(t, testMachine.ImagePins)
	restart, err := md.launchInputForRestart(orig)
	require.NoError(t, err)
	require.Empty(t, restart.ImagePins)
	require.Equal(t, tag, restart.Config.Image)

	cfg := &fly.MachineConfig{Image: tag, Containers: []*fly.ContainerConfig{{Image: "another:app"}, {Image: tag}}}
	require.Equal(t, pins, md.imagePins(cfg))
	cfg.Containers = cfg.Containers[:1]
	require.Empty(t, md.imagePins(cfg))
	cfg.Containers[0].Files = []*fly.File{{ImageConfig: new(".")}}
	require.NoError(t, md.updateContainerImage(cfg))
	require.Equal(t, pins, md.imagePins(cfg))
	require.Equal(t, tag, *cfg.Containers[0].Files[0].ImageConfig)
	cfg.Containers[0].Files = nil
	cfg.Files = []*fly.File{{ImageConfig: new(".")}}
	require.NoError(t, md.updateContainerImage(cfg))
	require.Equal(t, pins, md.imagePins(cfg))
	cfg.Files = nil
	cfg.Volumes = []*fly.VolumeConfig{{VolumeResource: fly.VolumeResource{Image: tag}}}
	require.Equal(t, pins, md.imagePins(cfg))
	require.Empty(t, md.imagePins(&fly.MachineConfig{Image: "another:app"}))

	for _, imagePin := range []string{"", pin} {
		m := NewManifest(md.app.Name, md.appConfig, MachineDeploymentArgs{DeploymentImage: tag, ImagePin: imagePin, ExplicitPin: imagePin != ""})
		var b bytes.Buffer
		require.NoError(t, m.Encode(&b))
		if imagePin == "" {
			require.NotContains(t, b.String(), "image_pin")
		}
		decoded, err := manifestFromReader(&b)
		require.NoError(t, err)
		args := argsFromManifest(decoded, md.app)
		require.Equal(t, tag, args.DeploymentImage)
		require.Equal(t, imagePin, args.ImagePin)
		require.Equal(t, imagePin != "", args.ExplicitPin)
	}
}

func TestExplicitImagePinMetadata(t *testing.T) {
	const tag = "docker.io/gitea/gitea:28.5.0"
	const pin = tag + "@sha256:f107dbfaa732063b31ee94aa728c4f5648a672259fd62bfaa245f9b7a53b5479"
	md, err := stabMachineDeployment(&appconfig.Config{AppName: "app"})
	require.NoError(t, err)
	md.img, md.imgPin, md.explicitPin = tag, pin, true
	launch, err := md.launchInputForLaunch("", nil)
	require.NoError(t, err)
	require.Equal(t, pin, launch.Config.Metadata[machine.ExplicitImagePinKey])
	orig := &fly.Machine{ID: "123", Config: launch.Config, HostStatus: fly.HostStatusOk, Region: "iad"}
	md.restartOnly = true
	md.explicitPin = false
	restart, err := md.launchInputForRestart(orig)
	require.NoError(t, err)
	require.Equal(t, pin, restart.Config.Metadata[machine.ExplicitImagePinKey])
	md.restartOnly = false
	update, err := md.launchInputForUpdate(orig)
	require.NoError(t, err)
	require.NotContains(t, update.Config.Metadata, machine.ExplicitImagePinKey)
	md.explicitPin = true
	orig.Config = update.Config
	update, err = md.launchInputForUpdate(orig)
	require.NoError(t, err)
	require.Equal(t, pin, update.Config.Metadata[machine.ExplicitImagePinKey])
	require.Equal(t, tag, update.Config.Image)

	md.img, md.imgPin = pin, ""
	launch, err = md.launchInputForLaunch("", nil)
	require.NoError(t, err)
	require.Equal(t, pin, launch.Config.Metadata[machine.ExplicitImagePinKey])
}

func TestInvalidDeploymentPin(t *testing.T) {
	ios, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), ios)
	const tag = "registry.fly.io/demo:latest"
	const pin = tag + "@sha256:f107dbfaa732063b31ee94aa728c4f5648a672259fd62bfaa245f9b7a53b5479"
	for _, tc := range []struct{ image, pin string }{
		{tag, tag + "@no"}, {tag, pin + "@extra"}, {"other:image", pin}, {pin, pin},
	} {
		_, err := NewMachineDeployment(ctx, MachineDeploymentArgs{DeploymentImage: tc.image, ImagePin: tc.pin})
		require.ErrorContains(t, err, "image pin")
	}
}

func Test_resolveUpdatedMachineConfig_Basic(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{
		AppName: "my-cool-app",
		Env: map[string]string{
			"PRIMARY_REGION": "scl",
			"OTHER":          "value",
		},
	})
	require.NoError(t, err)
	li, err := md.launchInputForLaunch("", nil)
	require.NoError(t, err)

	assert.Equal(t, &fly.LaunchMachineInput{
		Config: &fly.MachineConfig{
			Env: map[string]string{
				"PRIMARY_REGION":    "scl",
				"OTHER":             "value",
				"FLY_PROCESS_GROUP": "app",
			},
			Image: "super/balloon",
			Metadata: map[string]string{
				"fly_platform_version": "v2",
				"fly_process_group":    "app",
				"fly_release_id":       "",
				"fly_release_version":  "0",
				"fly_flyctl_version":   buildinfo.Version().String(),
			},
		},
		MinSecretsVersion: nil,
	}, li)
}

func TestSetMachinesForDeploymentRejectsDetachedProcessGroupMachinesForBluegreen(t *testing.T) {
	detachedMachine := testProcessGroupMachine("detached-app", "", map[string]string{
		fly.MachineConfigMetadataKeyFlyProcessGroup: fly.MachineProcessGroupApp,
	})
	md := testMachineDeploymentForSetMachines(t, "bluegreen", nil, []*fly.Machine{detachedMachine})

	err := md.setMachinesForDeployment(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "detached-app")
	assert.Contains(t, err.Error(), fly.MachineConfigMetadataKeyFlyPlatformVersion)
}

func TestSetMachinesForDeploymentRejectsDetachedDefaultProcessGroupMachinesForBluegreen(t *testing.T) {
	detachedMachine := testProcessGroupMachine("detached-app", "", nil)
	md := testMachineDeploymentForSetMachines(t, "bluegreen", nil, []*fly.Machine{detachedMachine})

	err := md.setMachinesForDeployment(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "detached-app")
	assert.Contains(t, err.Error(), fly.MachineConfigMetadataKeyFlyProcessGroup)
}

func TestSetMachinesForDeploymentAllowsDetachedProcessGroupMachinesForBluegreenWithManagedMachines(t *testing.T) {
	managedMachine := testFlyLaunchMachine("managed-app")
	detachedMachine := testProcessGroupMachine("detached-app", "", map[string]string{
		fly.MachineConfigMetadataKeyFlyProcessGroup: fly.MachineProcessGroupApp,
	})
	md := testMachineDeploymentForSetMachines(t, "bluegreen", []*fly.Machine{managedMachine}, []*fly.Machine{managedMachine, detachedMachine})

	err := md.setMachinesForDeployment(context.Background())

	require.NoError(t, err)
	machines := md.machineSet.GetMachines()
	require.Len(t, machines, 1)
	assert.Equal(t, "managed-app", machines[0].Machine().ID)
}

func TestSetMachinesForDeploymentAllowsDetachedProcessGroupMachinesForRolling(t *testing.T) {
	detachedMachine := testProcessGroupMachine("detached-app", "", map[string]string{
		fly.MachineConfigMetadataKeyFlyProcessGroup: fly.MachineProcessGroupApp,
	})
	md := testMachineDeploymentForSetMachines(t, "rolling", nil, []*fly.Machine{detachedMachine})

	err := md.setMachinesForDeployment(context.Background())

	require.NoError(t, err)
	assert.True(t, md.isFirstDeploy)
}

func TestSetMachinesForDeploymentOnlyPromisesAMachineWhenDeploying(t *testing.T) {
	for _, restartOnly := range []bool{false, true} {
		detachedMachine := testProcessGroupMachine("detached-app", "", nil)
		md := testMachineDeploymentForSetMachines(t, "rolling", nil, []*fly.Machine{detachedMachine})
		ios, _, _, errOut := iostreams.Test()
		md.io = ios
		md.restartOnly = restartOnly

		require.NoError(t, md.setMachinesForDeployment(t.Context()))
		if restartOnly {
			require.Empty(t, errOut.String(), "image recovery can still find a Launch Machine")
		} else {
			require.Contains(t, errOut.String(), "so we'll create one now.")
		}
	}
}

func TestSetMachinesForDeploymentDoesNotReportFilteredFlyLaunchMachinesAsDetached(t *testing.T) {
	managedMachine := testFlyLaunchMachine("managed-app")
	managedMachine.Region = "ord"
	detachedMachine := testProcessGroupMachine("detached-app", "iad", map[string]string{
		fly.MachineConfigMetadataKeyFlyProcessGroup: fly.MachineProcessGroupApp,
	})
	md := testMachineDeploymentForSetMachines(t, "bluegreen", []*fly.Machine{managedMachine}, []*fly.Machine{managedMachine, detachedMachine})
	md.onlyRegions = map[string]bool{"iad": true}

	err := md.setMachinesForDeployment(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "detached-app")
	assert.NotContains(t, err.Error(), "managed-app")
}

func TestSetMachinesForDeploymentIgnoresDetachedProcessGroupMachinesOutsideBluegreenFilters(t *testing.T) {
	detachedMachine := testProcessGroupMachine("detached-app", "lax", map[string]string{
		fly.MachineConfigMetadataKeyFlyProcessGroup: fly.MachineProcessGroupApp,
	})
	md := testMachineDeploymentForSetMachines(t, "bluegreen", nil, []*fly.Machine{detachedMachine})
	md.onlyRegions = map[string]bool{"iad": true}

	err := md.setMachinesForDeployment(context.Background())

	require.NoError(t, err)
	assert.True(t, md.isFirstDeploy)
}

func TestSetMachinesForDeploymentSkipsExcludedRegions(t *testing.T) {
	var machines []*fly.Machine
	for _, region := range []string{"iad", "ord", "lax"} {
		m := testFlyLaunchMachine("app-" + region)
		m.Region = region
		machines = append(machines, m)
	}
	md := testMachineDeploymentForSetMachines(t, "rolling", machines, machines)
	md.excludeRegions = map[string]bool{"iad": true}

	err := md.setMachinesForDeployment(context.Background())

	require.NoError(t, err)
	var deployed []string
	for _, m := range md.machineSet.GetMachines() {
		deployed = append(deployed, m.Machine().ID)
	}
	assert.ElementsMatch(t, []string{"app-ord", "app-lax"}, deployed)
}

func testFlyLaunchMachine(id string) *fly.Machine {
	return testProcessGroupMachine(id, "", map[string]string{
		fly.MachineConfigMetadataKeyFlyPlatformVersion: fly.MachineFlyPlatformVersion2,
		fly.MachineConfigMetadataKeyFlyProcessGroup:    fly.MachineProcessGroupApp,
	})
}

func TestUpdateOnlyProcessGroups(t *testing.T) {
	newMachine := func(id, region, group string) *fly.Machine {
		m := testFlyLaunchMachine(id)
		m.Region = region
		m.Config.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup] = group

		return m
	}
	old := newMachine("old", "xyz", "old")
	app := newMachine("app", "ord", "app")
	stoppedOld := newMachine("stopped", "xyz", "old")
	stoppedApp := newMachine("stopped", "ord", "app")
	stoppedOld.State, stoppedApp.State = fly.MachineStateStopped, fly.MachineStateStopped
	canary := newMachine("canary", "ord", "app")
	stray := newMachine("stray", "xyz", "old")
	canary.Config.Metadata["fly_canary"], stray.Config.Metadata["fly_canary"] = "true", "true"
	temporary := newMachine("test", "ord", "app")
	temporary.Config.AutoDestroy = true
	green := newMachine("green", "ord", "app")
	green.Cordoned = true
	green.Config.Metadata[flyctlBGLaunchIDMetadataKey] = "launch"
	replacement := newMachine("replacement", "ord", "app")
	replacement.Cordoned = true
	replacement.State = fly.MachineStateStopped
	replacement.Config.Metadata[fly.MachineConfigMetadataKeyFlyReleaseId] = "current"
	replacement.Config.Metadata[composeReplacementReleaseKey] = "current"
	previous := newMachine("previous", "ord", "app")
	previous.Cordoned = true
	previous.Config.Metadata[fly.MachineConfigMetadataKeyFlyReleaseId] = "current"
	previous.Config.Metadata[composeReplacementReleaseKey] = "older"
	incomplete := func(m *fly.Machine) *fly.Machine {
		copy := *m
		copy.HostStatus = fly.HostStatusUnreachable
		copy.IncompleteConfig, copy.Config = m.Config, nil
		return &copy
	}

	for _, tc := range []struct {
		name     string
		machines []*fly.Machine
		filter   string
		want     string
	}{
		{"rename", []*fly.Machine{old}, "", "block"},
		{"selected obsolete group", []*fly.Machine{old}, "obsolete", "block"},
		{"intentional scale to zero before deploy", nil, "", "skip"},
		{"stopped old group", []*fly.Machine{stoppedOld}, "", "block"},
		{"unreachable old group", []*fly.Machine{incomplete(old)}, "", "block"},
		{"unreachable stopped group", []*fly.Machine{incomplete(stoppedOld)}, "", "block"},
		{"unconfirmed survivor", []*fly.Machine{old, incomplete(app)}, "old", "block"},
		{"confirmed survivor", []*fly.Machine{incomplete(old), app}, "old", "remove"},
		{"unreachable leftover canary", []*fly.Machine{incomplete(stray)}, "", "remove"},
		{"unknown region", []*fly.Machine{newMachine("old", "", "old")}, "", "block"},
		{"multiple obsolete Machines", []*fly.Machine{old, stoppedOld}, "", "block"},
		{"temporary canary", []*fly.Machine{old, canary}, "", "block"},
		{"filtered auto destroy", []*fly.Machine{old, temporary}, "old", "block"},
		{"cordoned green", []*fly.Machine{old, green}, "old", "block"},
		{"staged replacement", []*fly.Machine{old, replacement}, "old", "block"},
		{"older replacement marker", []*fly.Machine{old, previous}, "old", "remove"},
		{"staged with stopped survivor", []*fly.Machine{old, green, stoppedApp}, "old", "remove"},
		{"leftover canary only", []*fly.Machine{stray}, "", "remove"},
		{"filtered survivor", []*fly.Machine{old, app}, "old", "remove"},
		{"stopped survivor", []*fly.Machine{old, stoppedApp}, "", "remove"},
		{"scaled to zero worker", []*fly.Machine{app}, "", "skip"},
		{"selected new group", []*fly.Machine{old}, "worker", "skip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			md := testMachineDeploymentForSetMachines(t, "rolling", tc.machines, nil)
			md.updateOnly = true
			md.appConfig.Processes = map[string]string{"app": "serve", "worker": "work"}
			switch tc.filter {
			case "obsolete":
				md.processGroups = map[string]bool{"old": true}
			case "old":
				md.onlyMachines = map[string]bool{"old": true}
			case "worker":
				md.processGroups = map[string]bool{"worker": true}
			}
			ios, _, out, _ := iostreams.Test()
			md.io = ios
			err := md.setMachinesForDeployment(t.Context())
			if tc.want == "block" {
				require.ErrorContains(t, err, "--update-only")
				require.True(t, flyerr.IsExpected(err))
				require.Contains(t, flyerr.GetErrorSuggestion(err), "fly deploy --process-groups")
				require.Contains(t, flyerr.GetErrorSuggestion(err), "fly scale count")
				require.Contains(t, flyerr.GetErrorSuggestion(err), "If both groups can run together")

				return
			}
			require.NoError(t, err)
			diff := md.resolveProcessGroupChanges()
			md.warnAboutProcessGroupChanges(diff)
			require.NotContains(t, out.String(), "create")
			if tc.want == "remove" {
				require.Len(t, diff.machinesToRemove, 1)
				require.Contains(t, out.String(), `destroy 1 "old" machine`)
				require.Contains(t, out.String(), "--update-only")
			} else {
				require.Empty(t, diff.machinesToRemove)
				require.Empty(t, out.String())
			}
		})
	}
}

func testProcessGroupMachine(id, region string, metadata map[string]string) *fly.Machine {
	return &fly.Machine{
		ID:     id,
		Region: region,
		State:  fly.MachineStateStarted,
		Config: &fly.MachineConfig{
			Metadata: metadata,
		},
	}
}

func testMachineDeploymentForSetMachines(t *testing.T, strategy string, flyLaunchMachines, activeMachines []*fly.Machine) *machineDeployment {
	t.Helper()

	ios, _, _, _ := iostreams.Test()
	client := &mock.FlapsClient{
		ListFlyAppsMachinesFunc: func(ctx context.Context, appName string) ([]*fly.Machine, *fly.Machine, error) {
			return flyLaunchMachines, nil, nil
		},
		ListActiveFunc: func(ctx context.Context, appName string) ([]*fly.Machine, error) {
			return activeMachines, nil
		},
	}

	return &machineDeployment{
		app:         &flaps.App{Name: "my-cool-app"},
		io:          ios,
		colorize:    ios.ColorScheme(),
		flapsClient: client,
		strategy:    strategy,
		appConfig: &appconfig.Config{
			HTTPService: &appconfig.HTTPService{
				Processes: []string{fly.MachineProcessGroupApp},
			},
		},
	}
}

// Test any LaunchMachineInput field that must not be set on a machine
// used to run release command.
func Test_resolveUpdatedMachineConfig_ReleaseCommand(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{
		AppName: "my-cool-app",
		Env: map[string]string{
			"PRIMARY_REGION": "scl",
			"OTHER":          "value",
		},
		Metrics: []*appconfig.Metrics{
			{
				MachineMetrics: &fly.MachineMetrics{
					Port: 9000,
					Path: "/prometheus",
				},
			},
		},
		Deploy: &appconfig.Deploy{
			ReleaseCommand: "touch sky",
		},
		Mounts: []appconfig.Mount{{
			Source:      "data",
			Destination: "/data",
		}},
		Checks: map[string]*appconfig.ToplevelCheck{
			"alive": {
				Port: new(8080),
				Type: new("tcp"),
			},
		},
		Statics: []appconfig.Static{{
			GuestPath: "/app/assets",
			UrlPrefix: "/statics",
		}},
		Services: []appconfig.Service{{
			Protocol:     "tcp",
			InternalPort: 8080,
		}},
	})
	require.NoError(t, err)

	// New app machine
	li, err := md.launchInputForLaunch("", nil)
	require.NoError(t, err)

	assert.Equal(t, &fly.LaunchMachineInput{
		Config: &fly.MachineConfig{
			Env: map[string]string{
				"PRIMARY_REGION":    "scl",
				"OTHER":             "value",
				"FLY_PROCESS_GROUP": "app",
			},
			Image: "super/balloon",
			Metadata: map[string]string{
				"fly_platform_version": "v2",
				"fly_process_group":    "app",
				"fly_release_id":       "",
				"fly_release_version":  "0",
				"fly_flyctl_version":   buildinfo.Version().String(),
			},
			Metrics: &fly.MachineMetrics{
				Port: 9000,
				Path: "/prometheus",
			},
			Mounts: []fly.MachineMount{{
				Name:   "data",
				Volume: "data",
				Path:   "/data",
			}},
			Statics: []*fly.Static{{
				GuestPath: "/app/assets",
				UrlPrefix: "/statics",
			}},
			Services: []fly.MachineService{{
				Protocol:     "tcp",
				InternalPort: 8080,
			}},
			Checks: map[string]fly.MachineCheck{
				"alive": {
					Port: new(8080),
					Type: new("tcp"),
				},
			},
		},
		MinSecretsVersion: nil,
	}, li)

	got, err := md.launchInputForReleaseCommand(nil)
	assert.NoError(t, err)

	// New release command machine
	assert.Equal(t, &fly.LaunchMachineInput{
		ImagePins: &map[string]string{"super/balloon": ""},
		Config: &fly.MachineConfig{
			Init: fly.MachineInit{
				Cmd: []string{"touch", "sky"},
			},
			Env: map[string]string{
				"PRIMARY_REGION":    "scl",
				"OTHER":             "value",
				"RELEASE_COMMAND":   "1",
				"FLY_PROCESS_GROUP": "fly_app_release_command",
			},
			Image: "super/balloon",
			Metadata: map[string]string{
				"fly_platform_version": "v2",
				"fly_process_group":    "fly_app_release_command",
				"fly_release_id":       "",
				"fly_release_version":  "0",
				"fly_flyctl_version":   buildinfo.Version().String(),
			},
			Restart: &fly.MachineRestart{
				Policy: fly.MachineRestartPolicyNo,
			},
			AutoDestroy: true,
			DNS: &fly.DNSConfig{
				SkipRegistration: true,
			},
			Guest: fly.MachinePresets["shared-cpu-2x"],
		},
		SkipLaunch:        true,
		MinSecretsVersion: nil,
	}, got)

	// Update existing release command machine
	origMachine := &fly.Machine{
		HostStatus: fly.HostStatusOk,
		Config: &fly.MachineConfig{
			Env: map[string]string{
				"PRIMARY_REGION": "different-region",
			},
			AutoDestroy: false,
			Restart: &fly.MachineRestart{
				Policy: fly.MachineRestartPolicyOnFailure,
			},
			Init: fly.MachineInit{
				Cmd: []string{"touch", "ground"},
			},
		},
	}

	got, err = md.launchInputForReleaseCommand(origMachine)
	assert.NoError(t, err)

	assert.Equal(t, &fly.LaunchMachineInput{
		ImagePins: &map[string]string{"super/balloon": ""},
		Config: &fly.MachineConfig{
			Env: map[string]string{
				"PRIMARY_REGION":    "scl",
				"OTHER":             "value",
				"RELEASE_COMMAND":   "1",
				"FLY_PROCESS_GROUP": "fly_app_release_command",
			},
			Image: "super/balloon",
			Metadata: map[string]string{
				"fly_platform_version": "v2",
				"fly_process_group":    "fly_app_release_command",
				"fly_release_id":       "",
				"fly_release_version":  "0",
				"fly_flyctl_version":   buildinfo.Version().String(),
			},
			Init: fly.MachineInit{
				Cmd: []string{"touch", "sky"},
			},
			Restart: &fly.MachineRestart{
				Policy: fly.MachineRestartPolicyNo,
			},
			AutoDestroy: true,
			DNS: &fly.DNSConfig{
				SkipRegistration: true,
			},
			Guest: fly.MachinePresets["shared-cpu-2x"],
		},
		SkipLaunch:        true,
		MinSecretsVersion: nil,
	}, got)
}

// Test Mounts
func Test_resolveUpdatedMachineConfig_Mounts(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{
		Mounts: []appconfig.Mount{{
			Source:      "data",
			Destination: "/data",
		}},
	})
	require.NoError(t, err)
	// New app machine
	li, err := md.launchInputForLaunch("", nil)
	require.NoError(t, err)

	assert.Equal(t, &fly.LaunchMachineInput{
		Config: &fly.MachineConfig{
			Image: "super/balloon",
			Metadata: map[string]string{
				"fly_platform_version": "v2",
				"fly_process_group":    "app",
				"fly_release_id":       "",
				"fly_release_version":  "0",
				"fly_flyctl_version":   buildinfo.Version().String(),
			},
			Env: map[string]string{
				"FLY_PROCESS_GROUP": "app",
			},
			Mounts: []fly.MachineMount{{
				Volume: "data",
				Path:   "/data",
				Name:   "data",
			}},
		},
		MinSecretsVersion: nil,
	}, li)

	origMachine := &fly.Machine{
		State:      fly.MachineStateStarted,
		HostStatus: fly.HostStatusOk,
		Config: &fly.MachineConfig{
			Mounts: []fly.MachineMount{{
				Volume: "vol_alreadyattached",
				Path:   "/data",
			}},
		},
	}

	// Reuse app machine
	li, err = md.launchInputForUpdate(origMachine)
	require.NoError(t, err)

	assert.Equal(t, &fly.LaunchMachineInput{
		Config: &fly.MachineConfig{
			Image: "super/balloon",
			Metadata: map[string]string{
				"fly_platform_version": "v2",
				"fly_process_group":    "app",
				"fly_release_id":       "",
				"fly_release_version":  "0",
				"fly_flyctl_version":   buildinfo.Version().String(),
			},
			Env: map[string]string{
				"FLY_PROCESS_GROUP": "app",
			},
			Mounts: []fly.MachineMount{{
				Volume: "vol_alreadyattached",
				Path:   "/data",
			}},
		},
		MinSecretsVersion: nil,
	}, li)
}

// A machine with a volume that fly.toml no longer mounts is replaced only
// once the user confirms. Without a terminal the error asked for --yes, but
// --yes was never consulted, so a headless deploy had no way through.
func TestValidateVolumeConfigVolumeNotInConfig(t *testing.T) {
	run := func(t *testing.T, ignoreYes bool, args ...string) error {
		t.Helper()

		md, err := stabMachineDeployment(&appconfig.Config{})
		require.NoError(t, err)
		md.ignoreYesFlag = ignoreYes

		ios, _, _, _ := iostreams.Test()
		md.io = ios
		md.colorize = ios.ColorScheme()
		md.machineSet = machine.NewMachineSet(nil, ios, "", []*fly.Machine{{
			ID:     "machine-with-volume",
			Region: "qmx",
			Config: &fly.MachineConfig{
				Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "app"},
				Mounts:   []fly.MachineMount{{Volume: "vol_data", Path: "/data"}},
			},
		}}, true)

		flags := pflag.NewFlagSet("deploy", pflag.ContinueOnError)
		flags.BoolP("yes", "y", false, "")
		require.NoError(t, flags.Parse(args))
		ctx := flagctx.NewContext(iostreams.NewContext(context.Background(), ios), flags)

		return md.validateVolumeConfig(ctx)
	}

	t.Run("headless without --yes says how to fix it", func(t *testing.T) {
		err := run(t, false)
		require.ErrorIs(t, err, prompt.ErrNonInteractive)
		require.ErrorContains(t, err, "[mounts]")
		require.False(t, flyerr.IsExpected(err))
	})

	t.Run("--yes confirms", func(t *testing.T) {
		require.NoError(t, run(t, false, "--yes"))
	})

	// fly secrets unset and fly consul detach take --yes only for
	// uniformity; it mustn't detach a volume for them.
	t.Run("--yes is ignored when the caller says so", func(t *testing.T) {
		err := run(t, true, "--yes")
		require.ErrorIs(t, err, prompt.ErrNonInteractive)
	})
}

func TestValidateVolumeConfigChangedMountSource(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{
		Mounts: []appconfig.Mount{{Source: "small", Destination: "/data"}},
	})
	require.NoError(t, err)
	ios, _, _, _ := iostreams.Test()
	md.machineSet = machine.NewMachineSet(nil, ios, "", []*fly.Machine{{
		ID: "machine-with-volume",
		Config: &fly.MachineConfig{
			Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "app"},
			Mounts:   []fly.MachineMount{{Volume: "vol_old", Name: "original", Path: "/data"}},
		},
	}}, true)

	err = md.validateVolumeConfig(context.Background())
	require.ErrorContains(t, err, `volume vol_old named "original" attached, but fly.toml specifies mount source "small"`)
	require.ErrorContains(t, err, `set the mount source to "original"`)
	require.True(t, flyerr.IsExpected(err))
}

func TestValidateVolumeConfigNewGroupRequiresVolumeInPrimaryRegion(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{
		PrimaryRegion: "qmx",
		Processes:     map[string]string{"worker": "/bin/worker"},
		Mounts: []appconfig.Mount{{
			Source:      "data",
			Destination: "/data",
			Processes:   []string{"worker"},
		}},
	})
	require.NoError(t, err)
	md.availableVolumeCounts = map[string]map[string]int{"data": {"syd": 1}}

	err = md.validateVolumeConfig(context.Background())
	require.ErrorContains(t, err, "requires an unattached 'data' volume in region 'qmx'")
	require.ErrorContains(t, err, "fly volume create data --region qmx")

	md.availableVolumeCounts["data"]["qmx"] = 1
	require.NoError(t, md.validateVolumeConfig(context.Background()))
}

func TestRestartOnlySkipsVolumeChecks(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{
		Mounts: []appconfig.Mount{{Source: "data", Destination: "/data"}},
	})
	require.NoError(t, err)
	md.restartOnly = true

	require.NoError(t, md.setVolumes(context.Background()))
	require.NoError(t, md.validateVolumeConfig(context.Background()))
}

func TestValidateVolumeConfigReservesSharedVolumesAcrossNewGroups(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{
		PrimaryRegion: "qmx",
		Processes: map[string]string{
			"alpha": "/bin/alpha",
			"beta":  "/bin/beta",
		},
		Mounts: []appconfig.Mount{{
			Source:      "shared_data",
			Destination: "/data",
			Processes:   []string{"alpha", "beta"},
		}},
	})
	require.NoError(t, err)
	md.availableVolumeCounts = map[string]map[string]int{"shared_data": {"qmx": 1}}

	err = md.validateVolumeConfig(context.Background())
	require.ErrorContains(t, err, "group 'beta' requires an unattached 'shared_data' volume")

	md.availableVolumeCounts["shared_data"]["qmx"] = 2
	require.NoError(t, md.validateVolumeConfig(context.Background()))
}

func TestValidateVolumeConfigReservesSharedVolumesAcrossExistingAndNewGroups(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{
		PrimaryRegion: "qmx",
		Processes: map[string]string{
			"alpha": "/bin/alpha",
			"beta":  "/bin/beta",
		},
		Mounts: []appconfig.Mount{{
			Source:      "shared_data",
			Destination: "/data",
			Processes:   []string{"alpha", "beta"},
		}},
	})
	require.NoError(t, err)
	ios, _, _, _ := iostreams.Test()
	md.io = ios
	md.colorize = ios.ColorScheme()
	md.machineSet = machine.NewMachineSet(nil, ios, "", []*fly.Machine{{
		ID:     "machine-alpha",
		Region: "qmx",
		Config: &fly.MachineConfig{
			Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "alpha"},
		},
	}}, true)
	md.availableVolumeCounts = map[string]map[string]int{"shared_data": {"qmx": 1}}

	err = md.validateVolumeConfig(context.Background())
	require.ErrorContains(t, err, "group 'beta' requires an unattached 'shared_data' volume")

	md.availableVolumeCounts["shared_data"]["qmx"] = 2
	require.NoError(t, md.validateVolumeConfig(context.Background()))

	// An update-only deploy skips beta but still needs a volume for alpha.
	md.updateOnly = true
	md.availableVolumeCounts["shared_data"]["qmx"] = 1
	require.NoError(t, md.validateVolumeConfig(t.Context()))

	md.availableVolumeCounts["shared_data"]["qmx"] = 0
	require.ErrorContains(t, md.validateVolumeConfig(t.Context()), "Process group 'alpha' needs volumes")
}

func TestSetVolumesOnlyCountsResolvableVolumes(t *testing.T) {
	attachedMachine := "machine-id"
	attachedAllocation := "allocation-id"
	client := &volumeListFlapsClient{volumes: []fly.Volume{
		{Name: "data", Region: "qmx", State: "created", HostStatus: "ok"},
		{Name: "data", Region: "syd", State: "created", HostStatus: "ok"},
		{Name: "data", Region: "qmx", State: "created", HostStatus: "unreachable"},
		{Name: "data", Region: "qmx", State: "created", HostStatus: "ok", AttachedMachine: &attachedMachine},
		{Name: "data", Region: "qmx", State: "created", HostStatus: "ok", AttachedAllocation: &attachedAllocation},
	}}
	md, err := stabMachineDeployment(&appconfig.Config{Mounts: []appconfig.Mount{{Source: "data", Destination: "/data"}}})
	require.NoError(t, err)
	md.flapsClient = client

	require.NoError(t, md.setVolumes(context.Background()))
	require.Equal(t, map[string]map[string]int{"data": {"qmx": 1, "syd": 1}}, md.availableVolumeCounts)
}

func TestProvisionVolumesOnFirstDeployReservesByNameAndRegion(t *testing.T) {
	client := &volumeListFlapsClient{}
	md, err := stabMachineDeployment(&appconfig.Config{
		PrimaryRegion: "qmx",
		Processes: map[string]string{
			"alpha": "/bin/alpha",
			"beta":  "/bin/beta",
		},
		Mounts: []appconfig.Mount{{
			Source:      "shared_data",
			Destination: "/data",
			Processes:   []string{"alpha", "beta"},
		}},
	})
	require.NoError(t, err)
	ios, _, _, _ := iostreams.Test()
	md.io = ios
	md.colorize = ios.ColorScheme()
	md.flapsClient = client
	md.isFirstDeploy = true
	md.availableVolumeCounts = map[string]map[string]int{"shared_data": {"qmx": 1, "syd": 1}}

	require.NoError(t, md.provisionVolumesOnFirstDeploy(context.Background()))
	require.Len(t, client.createRequests, 1)
	require.Equal(t, "shared_data", client.createRequests[0].Name)
	require.Equal(t, "qmx", client.createRequests[0].Region)
	require.Equal(t, 2, md.availableVolumeCounts["shared_data"]["qmx"])
}

func TestValidateVolumeConfigReplacementChecksCountByRegion(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{
		PrimaryRegion: "qmx",
		Processes:     map[string]string{"worker": "/bin/worker"},
		Mounts: []appconfig.Mount{{
			Source:      "data",
			Destination: "/data",
			Processes:   []string{"worker"},
		}},
	})
	require.NoError(t, err)
	machines := []*fly.Machine{
		{ID: "machine-1", Region: "qmx", Config: &fly.MachineConfig{Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "worker"}}},
		{ID: "machine-2", Region: "qmx", Config: &fly.MachineConfig{Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "worker"}}},
	}
	ios, _, _, _ := iostreams.Test()
	md.io = ios
	md.colorize = ios.ColorScheme()
	md.machineSet = machine.NewMachineSet(nil, ios, "", machines, true)
	md.availableVolumeCounts = map[string]map[string]int{"data": {"qmx": 1, "syd": 2}}

	err = md.validateVolumeConfig(context.Background())
	require.ErrorContains(t, err, "Process group 'worker' needs volumes with name 'data'")
	require.ErrorContains(t, err, "qmx=1")
	require.True(t, flyerr.IsExpected(err))

	md.availableVolumeCounts["data"]["qmx"] = 2
	require.NoError(t, md.validateVolumeConfig(context.Background()))
}

func TestMissingVolumeIsExpectedUnlessOneIsOutOfReach(t *testing.T) {
	seen, unseen := "machine-seen", "machine-unseen"

	cases := []struct {
		name     string
		volumes  []fly.Volume
		expected bool
	}{
		{"no volumes", nil, true},
		{"other region", []fly.Volume{{Name: "data", Region: "syd", HostStatus: "unreachable"}}, true},
		{"other name", []fly.Volume{{Name: "logs", Region: "qmx", HostStatus: "unreachable"}}, true},
		{"attached to a seen Machine", []fly.Volume{{Name: "data", Region: "qmx", HostStatus: "ok", AttachedMachine: &seen}}, true},
		{"attached to an unseen Machine", []fly.Volume{{Name: "data", Region: "qmx", HostStatus: "ok", AttachedMachine: &unseen}}, false},
		{"attached to an unseen Machine in another region", []fly.Volume{{Name: "data", Region: "syd", HostStatus: "ok", AttachedMachine: &unseen}}, false},
		{"other name attached to an unseen Machine", []fly.Volume{{Name: "logs", Region: "qmx", HostStatus: "ok", AttachedMachine: &unseen}}, true},
		{"unreachable host", []fly.Volume{{Name: "data", Region: "qmx", HostStatus: "unreachable"}}, false},
		{"attached on an unreachable host", []fly.Volume{{Name: "data", Region: "qmx", HostStatus: "unreachable", AttachedMachine: &seen}}, false},
		{"unknown host status", []fly.Volume{{Name: "data", Region: "qmx", HostStatus: "unknown"}}, false},
	}
	groups := []struct {
		name    string
		process string
		message string
	}{
		{"new group", "worker", "requires an unattached 'data' volume in region 'qmx'"},
		{"existing group", "app", "Process group 'app' needs volumes with name 'data'"},
	}

	for _, group := range groups {
		for _, tc := range cases {
			t.Run(group.name+"/"+tc.name, func(t *testing.T) {
				md, err := stabMachineDeployment(&appconfig.Config{
					PrimaryRegion: "qmx",
					Processes:     map[string]string{group.process: "/bin/start"},
					Mounts:        []appconfig.Mount{{Source: "data", Destination: "/data", Processes: []string{group.process}}},
				})
				require.NoError(t, err)
				ios, _, _, _ := iostreams.Test()
				md.machineSet = machine.NewMachineSet(nil, ios, "", []*fly.Machine{
					{
						ID:     "machine-without-volume",
						Region: "qmx",
						Config: &fly.MachineConfig{Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "app"}},
					},
					{
						ID:     seen,
						Region: "qmx",
						Config: &fly.MachineConfig{
							Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "app"},
							Mounts:   []fly.MachineMount{{Name: "data", Path: "/data"}},
						},
					},
				}, true)
				md.flapsClient = &volumeListFlapsClient{volumes: tc.volumes}
				require.NoError(t, md.setVolumes(t.Context()))

				err = md.validateVolumeConfig(t.Context())
				require.ErrorContains(t, err, group.message)
				require.Equal(t, tc.expected, flyerr.IsExpected(err))
			})
		}
	}
}

func Test_launchInputForRestart_nilConfig(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{})
	assert.NoError(t, err)

	got, err := md.launchInputForRestart(&fly.Machine{
		ID:               "unreachable",
		HostStatus:       fly.HostStatusUnreachable,
		IncompleteConfig: &fly.MachineConfig{},
	})
	assert.Nil(t, got)
	assert.ErrorContains(t, err, `can't restart machine unreachable: its host status is "unreachable"`)
}

func TestMachineFilesReleaseRoundTrip(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("api", 0o700))
	require.NoError(t, os.WriteFile("api/compose.yaml", []byte("services:\n  web:\n    image: nested\n"), 0o600))
	require.NoError(t, os.WriteFile("compose.yaml", []byte("services:\n  web:\n    image: root\n"), 0o600))
	app := &flaps.App{Name: "sample", Status: "deployed"}
	orig := &fly.Machine{ID: "m1", State: fly.MachineStateStarted, Config: &fly.MachineConfig{
		Image: "example", Files: []*fly.File{{GuestPath: "/config", RawValue: new("b2xk")}},
	}}
	ios, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), ios)
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
			return []*fly.Machine{orig}, nil
		},
		ListFlyAppsMachinesFunc: func(context.Context, string) ([]*fly.Machine, *fly.Machine, error) {
			return []*fly.Machine{orig}, nil, nil
		},
	})
	var stored fly.Definition
	var latest uiex.Release
	ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
		ListReleasesFunc: func(context.Context, string, int) ([]uiex.Release, error) {
			return []uiex.Release{latest}, nil
		},
		CreateReleaseFunc: func(_ context.Context, req uiex.CreateReleaseRequest) (*uiex.Release, error) {
			body, err := json.Marshal(req.Definition)
			require.NoError(t, err)
			require.NotContains(t, string(body), "b2xk")
			require.NotContains(t, string(body), "bmV3")
			stored = nil
			require.NoError(t, json.Unmarshal(body, &stored))
			latest = uiex.Release{ID: "r1", Status: "complete", ImageRef: req.Image}
			require.NoError(t, json.Unmarshal(body, &latest.Config))

			return &latest, nil
		},
	})
	t.Run("auto detection requires local config", func(t *testing.T) {
		cfg := &appconfig.Config{AppName: app.Name, Build: &appconfig.Build{Compose: &appconfig.BuildCompose{}}}
		cfg.SetConfigFilePath("api/fly.toml")
		_, err := NewMachineDeployment(appconfig.WithConfig(ctx, cfg), MachineDeploymentArgs{App: app, DeploymentImage: "example"})
		require.NoError(t, err)
		reloaded, err := appconfig.FromDefinition(&stored)
		require.NoError(t, err)
		// Only an explicitly loaded local config can discover Compose files.
		_, err = reloaded.ToMachineConfig("app", nil)
		require.ErrorContains(t, err, "local fly.toml")
		require.Empty(t, reloaded.Build.Compose.File)
		require.NoError(t, reloaded.WriteToFile("api/fly.toml"))
		for _, tc := range []struct{ dir, path, image string }{
			{".", "api/fly.toml", "root"},
			{"api", "fly.toml", "nested"},
		} {
			t.Run(tc.image, func(t *testing.T) {
				t.Chdir(tc.dir)
				saved, err := appconfig.LoadConfig(tc.path)
				require.NoError(t, err)
				m, err := saved.ToMachineConfig("app", nil)
				require.NoError(t, err)
				require.Len(t, m.Containers, 1)
				require.Equal(t, tc.image, m.Containers[0].Image)
			})
		}
		t.Chdir(t.TempDir())
		err, details := reloaded.Validate(ctx)
		require.Error(t, err)
		require.Contains(t, details, "local fly.toml")
		_, err = NewMachineDeployment(appconfig.WithConfig(ctx, reloaded), MachineDeploymentArgs{App: app, RestartOnly: true})
		require.NoError(t, err)
		require.Empty(t, reloaded.Build.Compose.File)
	})
	t.Run("saved release after file overrides", func(t *testing.T) {
		declared := []appconfig.File{
			{GuestPath: "/remove", RawValue: "original"},
			{GuestPath: "/replace", SecretName: "ORIGINAL"},
			{GuestPath: "/keep", SecretName: "KEEP"},
		}
		cfg := &appconfig.Config{AppName: app.Name, Files: slices.Clone(declared)}
		replacement := &fly.File{GuestPath: "/replace", RawValue: new("bmV3")}
		md, err := NewMachineDeployment(appconfig.WithConfig(ctx, cfg), MachineDeploymentArgs{
			App: app, DeploymentImage: "example",
			Files: []*fly.File{{GuestPath: "/remove"}, replacement},
		})
		require.NoError(t, err)
		require.Equal(t, declared, cfg.Files)
		input, err := md.(*machineDeployment).launchInputForLaunch("app", nil)
		require.NoError(t, err)
		kept := &fly.File{GuestPath: "/keep", SecretName: new("KEEP")}
		require.ElementsMatch(t, []*fly.File{replacement, kept}, input.Config.Files)

		reloaded, err := appconfig.FromDefinition(&stored)
		require.NoError(t, err)
		require.Equal(t, declared, reloaded.Files)
		path := filepath.Join(t.TempDir(), "fly.toml")
		require.NoError(t, reloaded.WriteToFile(path))
		saved, err := appconfig.LoadConfig(path)
		require.NoError(t, err)
		require.Equal(t, declared, saved.Files)
	})
	t.Run("restart after file override", func(t *testing.T) {
		// The Machine has the override, while the release only has the declaration.
		declared := []appconfig.File{{GuestPath: "/config", RawValue: "declared"}}
		override := []appconfig.File{{GuestPath: "/config", RawValue: "old"}}
		cfg := &appconfig.Config{AppName: app.Name, Files: declared}
		_, err := NewMachineDeployment(appconfig.WithConfig(ctx, cfg), MachineDeploymentArgs{
			App: app, DeploymentImage: "example", Files: orig.Config.Files,
		})
		require.NoError(t, err)
		require.Equal(t, orig.Config.Files, cfg.MergedFiles)
		definition, err := json.Marshal(stored)
		require.NoError(t, err)

		for _, tc := range []struct {
			name, definition        string
			lookupErr               error
			wantConfig, wantRelease []appconfig.File
		}{
			{"stored config", string(definition), nil, declared, declared},
			{"missing config", "null", nil, override, nil},
			{"lookup failure", "", &graphql.HTTPError{StatusCode: http.StatusServiceUnavailable}, override, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				restartCtx := flyutil.NewContextWithClient(ctx, &mock.Client{GenqClientFunc: func() graphql.Client {
					return mock.GraphQLClient(func(_ context.Context, _ *graphql.Request, resp *graphql.Response) error {
						if tc.lookupErr != nil {
							return tc.lookupErr
						}

						return json.Unmarshal([]byte(`{"app":{"currentReleaseUnprocessed":{"configDefinition":`+tc.definition+`}}}`), resp.Data)
					})
				}})
				remote, err := appconfig.FromRemoteApp(restartCtx, app.Name)
				require.NoError(t, err)
				require.Equal(t, tc.wantConfig, remote.Files)

				md, err := NewMachineDeployment(appconfig.WithConfig(restartCtx, remote), MachineDeploymentArgs{App: app, RestartOnly: true})
				require.NoError(t, err)
				input, err := md.(*machineDeployment).launchInputForRestart(orig)
				require.NoError(t, err)
				require.Equal(t, orig.Config.Files, input.Config.Files)
				require.Equal(t, tc.wantConfig, remote.Files)

				reloaded, err := appconfig.FromDefinition(&stored)
				require.NoError(t, err)
				require.Equal(t, tc.wantRelease, reloaded.Files)
			})
		}
	})
	t.Run("restart without the original override", func(t *testing.T) {
		cfg := &appconfig.Config{AppName: app.Name, MachineConfig: `{"files":[{"guest_path":"/config","local_path":"../external"}]}`}
		_, err := NewMachineDeployment(appconfig.WithConfig(ctx, cfg), MachineDeploymentArgs{App: app, DeploymentImage: "example", Files: orig.Config.Files})
		require.NoError(t, err)
		reloaded, err := appconfig.FromDefinition(&stored)
		require.NoError(t, err)
		restartCtx := appconfig.WithConfig(ctx, reloaded)
		args := MachineDeploymentArgs{App: app, RestartOnly: true}
		md, err := NewMachineDeployment(restartCtx, args)
		require.NoError(t, err)
		input, err := md.(*machineDeployment).launchInputForRestart(orig)
		require.NoError(t, err)
		require.Equal(t, orig.Config.Files, input.Config.Files)
		require.Equal(t, cfg.MachineConfig, stored["machine_config"])
		reloaded.Processes = map[string]string{"app": "unclosed '"}
		_, err = NewMachineDeployment(restartCtx, args)
		require.ErrorContains(t, err, "not valid")
	})
	t.Run("restart with a stored mount without a destination", func(t *testing.T) {
		cfg := &appconfig.Config{AppName: app.Name, Mounts: []appconfig.Mount{{Source: "data"}}}
		mountCtx := appconfig.WithConfig(ctx, cfg)
		_, err := NewMachineDeployment(mountCtx, MachineDeploymentArgs{App: app, DeploymentImage: "example"})
		require.ErrorContains(t, err, "not valid")
		_, err = NewMachineDeployment(mountCtx, MachineDeploymentArgs{App: app, RestartOnly: true})
		require.NoError(t, err)
	})
}

func TestDetermineAppConfigForMachinesMissingLocalFile(t *testing.T) {
	cfg := &appconfig.Config{Files: []appconfig.File{{GuestPath: "/fixture", LocalPath: filepath.Join(t.TempDir(), "missing")}}}
	ctx := appconfig.WithConfig(context.Background(), cfg)
	_, err := determineAppConfigForMachines(ctx, MachineDeploymentArgs{})
	require.ErrorContains(t, err, "could not read file")
	_, err = determineAppConfigForMachines(ctx, MachineDeploymentArgs{RestartOnly: true})
	require.NoError(t, err)
}

func Test_resolveUpdatedMachineConfig_restartOnly(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{
		Env: map[string]string{
			"Ignore": "me",
		},
		Mounts: []appconfig.Mount{{
			Source:      "data",
			Destination: "/data",
		}},
	})
	assert.NoError(t, err)
	md.img = "SHOULD-NOT-USE-THIS-TAG"

	encoded := "AP8K"
	origMachine := &fly.Machine{
		State:      fly.MachineStateStarted,
		HostStatus: fly.HostStatusOk,
		ID:         "OrigID",
		Config: &fly.MachineConfig{
			Image: "instead-use/the-redmoon",
			Files: []*fly.File{{GuestPath: "/fixture", RawValue: &encoded}},
		},
	}

	got, err := md.launchInputForRestart(origMachine)
	assert.NoError(t, err)

	assert.Equal(t, &fly.LaunchMachineInput{
		ID: "OrigID",
		Config: &fly.MachineConfig{
			Image: "instead-use/the-redmoon",
			Files: []*fly.File{{GuestPath: "/fixture", RawValue: &encoded}},
			Metadata: map[string]string{
				"fly_platform_version": "v2",
				"fly_process_group":    "app",
				"fly_release_id":       "",
				"fly_release_version":  "0",
				"fly_flyctl_version":   buildinfo.Version().String(),
			},
		},
		MinSecretsVersion: nil,
	}, got)
}

// Test machineDeployment.restartOnlyProcessGroup
func Test_resolveUpdatedMachineConfig_restartOnlyProcessGroup(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{
		Env: map[string]string{
			"Ignore": "me",
		},
		Mounts: []appconfig.Mount{{
			Source:      "data",
			Destination: "/data",
		}},
	})
	md.releaseVersion = 2
	assert.NoError(t, err)
	md.img = "SHOULD-NOT-USE-THIS-TAG"

	origMachine := &fly.Machine{
		State:      fly.MachineStateStarted,
		HostStatus: fly.HostStatusOk,
		ID:         "OrigID",
		Config: &fly.MachineConfig{
			Image: "instead-use/the-redmoon",
			Metadata: map[string]string{
				"fly_process_group":   "awesome-group",
				"fly_release_version": "1",
				// The app isn't managed postgres, so this
				// should end up stripped out.
				"fly-managed-postgres": "true",
			},
		},
	}

	got, err := md.launchInputForRestart(origMachine)
	assert.NoError(t, err)

	assert.Equal(t, &fly.LaunchMachineInput{
		ID: "OrigID",
		Config: &fly.MachineConfig{
			Image: "instead-use/the-redmoon",
			Metadata: map[string]string{
				"fly_platform_version": "v2",
				"fly_process_group":    "awesome-group",
				"fly_release_id":       "",
				"fly_release_version":  "2",
				"fly_flyctl_version":   buildinfo.Version().String(),
			},
		},
		MinSecretsVersion: nil,
	}, got)
}

// Services that need a dedicated IP (UDP, or TCP off 80/443) are allocated one
// only if the user says yes. Without a terminal nobody can, and the deploy
// used to finish with no IPs, no message and exit 0: an unreachable app.
func TestProvisionIpsOnFirstDeployDedicatedNonInteractive(t *testing.T) {
	for _, tc := range []struct {
		name    string
		service appconfig.Service
		wantV6  bool
	}{
		{
			name:    "udp needs a dedicated ipv4",
			service: appconfig.Service{Protocol: "udp", InternalPort: 5000, Ports: []fly.MachinePort{{Port: new(5000)}}},
		},
		{
			name:    "tcp off 80/443 needs dedicated ipv4 and ipv6",
			service: appconfig.Service{Protocol: "tcp", InternalPort: 5432, Ports: []fly.MachinePort{{Port: new(5432)}}},
			wantV6:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			md, err := stabMachineDeployment(&appconfig.Config{
				AppName:  "my-cool-app",
				Services: []appconfig.Service{tc.service},
			})
			require.NoError(t, err)

			ios, _, _, errOut := iostreams.Test()
			md.io = ios
			md.colorize = ios.ColorScheme()
			md.isFirstDeploy = true

			assigned := 0
			md.flapsClient = &mock.FlapsClient{
				GetIPAssignmentsFunc: func(context.Context, string) (*flaps.ListIPAssignmentsResponse, error) {
					return &flaps.ListIPAssignmentsResponse{}, nil
				},
				AssignIPFunc: func(context.Context, string, flaps.AssignIPRequest) (*flaps.AssignIPResponse, error) {
					assigned++

					return nil, errors.New("unexpected")
				},
			}

			ctx := iostreams.NewContext(context.Background(), ios)
			require.NoError(t, md.provisionIpsOnFirstDeploy(ctx, "", "my-org"))
			require.Zero(t, assigned, "dedicated IPs cost money and need a yes")

			// The commands have to work without a terminal too: allocate-v4
			// refuses without --yes, and --yes is agreeing to a charge.
			notice := errOut.String()
			require.Contains(t, notice, "fly ips allocate-v4 --yes -a my-cool-app")
			require.Contains(t, notice, "$2/mo")
			if tc.wantV6 {
				require.Contains(t, notice, "fly ips allocate-v6 -a my-cool-app")
			} else {
				require.NotContains(t, notice, "allocate-v6")
			}
		})
	}
}

func TestProvisionIpsOnFirstDeployPrivateNetwork(t *testing.T) {
	tests := []struct {
		name        string
		appNetwork  string
		wantNetwork string
	}{
		{name: "default network is sent by its empty name", appNetwork: flapsutil.DefaultNetwork, wantNetwork: ""},
		{name: "unset network", appNetwork: "", wantNetwork: ""},
		{name: "custom network", appNetwork: "preview", wantNetwork: "preview"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			md, err := stabMachineDeployment(&appconfig.Config{
				AppName: "my-cool-app",
				Services: []appconfig.Service{{
					Protocol:     "tcp",
					InternalPort: 8080,
				}},
			})
			require.NoError(t, err)

			var requests []flaps.AssignIPRequest
			ios, _, _, _ := iostreams.Test()
			md.io = ios
			md.colorize = ios.ColorScheme()
			md.isFirstDeploy = true
			md.app.Network = tt.appNetwork
			md.flapsClient = &mock.FlapsClient{
				GetIPAssignmentsFunc: func(context.Context, string) (*flaps.ListIPAssignmentsResponse, error) {
					return &flaps.ListIPAssignmentsResponse{}, nil
				},
				AssignIPFunc: func(_ context.Context, _ string, req flaps.AssignIPRequest) (*flaps.AssignIPResponse, error) {
					requests = append(requests, req)
					ip := "fdaa:0:1::3"

					return &flaps.AssignIPResponse{IP: &ip}, nil
				},
			}

			require.NoError(t, md.provisionIpsOnFirstDeploy(context.Background(), "private", "my-org"))
			require.Equal(t, []flaps.AssignIPRequest{{
				Type:         flaps.IPAssignmentTypePrivateV6,
				Organization: "my-org",
				Network:      tt.wantNetwork,
			}}, requests)
		})
	}
}

func TestSetMachinesForDeploymentVerifiesMissingProcessGroups(t *testing.T) {
	machineIn := func(id, group, region string) *fly.Machine {
		m := testFlyLaunchMachine(id)
		m.Config.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup] = group
		m.Region = region
		return m
	}
	worker := machineIn("worker", "worker", "iad")
	replica := machineIn("replica", "replica", "ord")
	partial := []*fly.Machine{replica}
	full := []*fly.Machine{replica, worker}
	for _, tc := range []struct {
		name             string
		strategy         string
		status           string
		reads            [][]*fly.Machine
		releaseReads     []*fly.Machine
		regions          []fly.Region
		regionalMachines map[string][]*fly.Machine
		regionsErr       error
		regionalErr      map[string]error
		onlyRegions      map[string]bool
		wantError        string
		wantRelease      bool
		wantWorker       bool
		wantRegional     bool
	}{
		{name: "complete global inventory", strategy: "bluegreen", status: "deployed", reads: [][]*fly.Machine{full}},
		{name: "global refresh recovers", strategy: "bluegreen", status: "deployed", reads: [][]*fly.Machine{partial, full}},
		{
			name:             "regional read finds omitted group",
			strategy:         "bluegreen",
			status:           "deployed",
			reads:            [][]*fly.Machine{partial, partial},
			regions:          []fly.Region{{Code: "iad"}, {Code: "ord"}},
			regionalMachines: map[string][]*fly.Machine{"iad": {worker}},
			wantError:        "Machine inventory is incomplete",
			wantRegional:     true,
		},
		{
			name:         "genuinely empty group",
			strategy:     "bluegreen",
			status:       "deployed",
			reads:        [][]*fly.Machine{partial, partial},
			regions:      []fly.Region{{Code: "iad"}, {Code: "ord"}},
			wantWorker:   true,
			wantRegional: true,
		},
		{
			name:         "refresh preserves release command machine",
			strategy:     "bluegreen",
			status:       "deployed",
			reads:        [][]*fly.Machine{partial, partial},
			releaseReads: []*fly.Machine{testFlyLaunchMachine("release"), nil},
			regions:      []fly.Region{{Code: "iad"}},
			wantRelease:  true,
			wantWorker:   true,
			wantRegional: true,
		},
		{
			name:             "deploy filters exclude omitted group machines",
			strategy:         "bluegreen",
			status:           "deployed",
			reads:            [][]*fly.Machine{partial, partial},
			regions:          []fly.Region{{Code: "iad"}, {Code: "ord"}},
			regionalMachines: map[string][]*fly.Machine{"iad": {worker}},
			onlyRegions:      map[string]bool{"ord": true},
			wantWorker:       true,
			wantRegional:     true,
		},
		{
			name:         "regional error fails closed",
			strategy:     "bluegreen",
			status:       "deployed",
			reads:        [][]*fly.Machine{partial, partial},
			regions:      []fly.Region{{Code: "iad"}},
			regionalErr:  map[string]error{"iad": errors.New("unavailable")},
			wantError:    "could not verify whether the Machine inventory is complete in iad",
			wantRegional: true,
		},
		{
			name:       "regions error fails closed",
			strategy:   "bluegreen",
			status:     "deployed",
			reads:      [][]*fly.Machine{partial, partial},
			regionsErr: errors.New("unavailable"),
			wantError:  "could not verify whether the Machine inventory is complete",
		},
		{
			name:      "no usable regions fails closed",
			strategy:  "bluegreen",
			status:    "deployed",
			reads:     [][]*fly.Machine{partial, partial},
			regions:   []fly.Region{{Code: ""}},
			wantError: "Fly returned no regions",
		},
		{name: "first deployment", strategy: "bluegreen", reads: [][]*fly.Machine{nil}, wantWorker: true},
		{name: "rolling deploy remains unchanged", strategy: "rolling", status: "deployed", reads: [][]*fly.Machine{partial}, wantWorker: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			md := testMachineDeploymentForSetMachines(t, tc.strategy, nil, nil)
			md.app.Status = tc.status
			md.appConfig.Processes = map[string]string{"replica": "replica", "worker": "worker"}
			md.onlyRegions = tc.onlyRegions
			reads := 0
			md.flapsClient.(*mock.FlapsClient).ListFlyAppsMachinesFunc = func(context.Context, string) ([]*fly.Machine, *fly.Machine, error) {
				require.Less(t, reads, len(tc.reads))
				read := reads
				reads++
				var releaseMachine *fly.Machine
				if read < len(tc.releaseReads) {
					releaseMachine = tc.releaseReads[read]
				}

				return tc.reads[read], releaseMachine, nil
			}
			regionalReads := make(map[string]int)
			var regionalReadsMu sync.Mutex
			md.flapsClient.(*mock.FlapsClient).GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) {
				return &flaps.RegionData{Regions: tc.regions}, tc.regionsErr
			}
			md.flapsClient.(*mock.FlapsClient).ListFunc = func(_ context.Context, _ string, filters string) ([]*fly.Machine, error) {
				values, parseErr := url.ParseQuery(filters)
				require.NoError(t, parseErr)
				region := values.Get("region")
				regionalReadsMu.Lock()
				regionalReads[region]++
				regionalReadsMu.Unlock()

				return tc.regionalMachines[region], tc.regionalErr[region]
			}
			err := md.setMachinesForDeployment(t.Context())
			require.Equal(t, len(tc.reads), reads)
			regionalReadsMu.Lock()
			gotRegional := len(regionalReads) > 0
			regionalReadsMu.Unlock()
			require.Equal(t, tc.wantRegional, gotRegional)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				require.Nil(t, md.machineSet)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantRelease, !md.releaseCommandMachine.IsEmpty())
			changes := md.resolveProcessGroupChanges()
			require.Equal(t, tc.wantWorker, changes.groupsNeedingMachines["worker"])
		})
	}
}

func TestSetMachinesForDeploymentNormalizesDefaultGroupDuringRegionalVerification(t *testing.T) {
	legacyDefault := testFlyLaunchMachine("legacy-default")
	delete(legacyDefault.Config.Metadata, fly.MachineConfigMetadataKeyFlyProcessGroup)
	legacyDefault.Region = "iad"

	md := testMachineDeploymentForSetMachines(t, "bluegreen", nil, nil)
	md.app.Status = "deployed"
	md.appConfig.Processes = map[string]string{fly.MachineProcessGroupApp: "server"}
	md.processGroups = map[string]bool{fly.MachineProcessGroupApp: true}
	reads := 0
	client := md.flapsClient.(*mock.FlapsClient)
	client.ListFlyAppsMachinesFunc = func(context.Context, string) ([]*fly.Machine, *fly.Machine, error) {
		reads++

		return nil, nil, nil
	}
	client.GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) {
		return &flaps.RegionData{Regions: []fly.Region{{Code: "iad"}}}, nil
	}
	client.ListFunc = func(context.Context, string, string) ([]*fly.Machine, error) {
		return []*fly.Machine{legacyDefault}, nil
	}

	err := md.setMachinesForDeployment(t.Context())
	require.Equal(t, 2, reads)
	require.ErrorContains(t, err, "Machine inventory is incomplete")
	require.Nil(t, md.machineSet)
}

func TestSetMachinesForDeploymentNormalizesDefaultGroupBeforeFiltering(t *testing.T) {
	legacyDefault := testFlyLaunchMachine("legacy-default")
	delete(legacyDefault.Config.Metadata, fly.MachineConfigMetadataKeyFlyProcessGroup)

	md := testMachineDeploymentForSetMachines(t, "bluegreen", []*fly.Machine{legacyDefault}, nil)
	md.app.Status = "deployed"
	md.appConfig.Processes = map[string]string{fly.MachineProcessGroupApp: "server"}
	md.processGroups = map[string]bool{fly.MachineProcessGroupApp: true}

	require.NoError(t, md.setMachinesForDeployment(t.Context()))
	require.Len(t, md.machineSet.GetMachines(), 1)
	require.False(t, md.resolveProcessGroupChanges().groupsNeedingMachines[fly.MachineProcessGroupApp])
}

func TestUpdateOnlyInterruptedRename(t *testing.T) {
	for _, filter := range []string{"all", "only", "exclude", "process group", "unrelated"} {
		t.Run(filter, func(t *testing.T) {
			old, next := testFlyLaunchMachine("original"), testFlyLaunchMachine("next")
			old.Config.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup] = "old"
			next.State, next.Cordoned = fly.MachineStateStopped, true
			next.Config.Metadata[stagedGroupKey] = old.ID
			md := testMachineDeploymentForSetMachines(t, "rolling", []*fly.Machine{old, next}, nil)
			md.updateOnly = true
			switch filter {
			case "only", "unrelated":
				md.onlyMachines = map[string]bool{old.ID: true}
			case "exclude":
				md.excludeMachines = map[string]bool{next.ID: true}
			case "process group":
				md.processGroups = map[string]bool{"old": true}
			}
			if filter == "unrelated" {
				next.Config.Metadata[stagedGroupKey] = "other"
			}
			err := md.setMachinesForDeployment(t.Context())
			if filter == "unrelated" {
				require.ErrorContains(t, err, "--update-only")
				require.NotContains(t, err.Error(), "staged to replace")

				return
			}
			require.ErrorContains(t, err, "Machine next was staged to replace original")
			require.Contains(t, flyerr.GetErrorSuggestion(err), "fly machine status")
			require.NotContains(t, flyerr.GetErrorSuggestion(err), "fly scale count")
		})
	}
}

func TestUpdateOnlyBeforeRemoval(t *testing.T) {
	for _, kind := range []string{"gone", "kept", "cancelled", "unmanaged", "temporary", "unconfirmed", "busy", "changed", "expired", "archived", "unknown host", "missing host", "unreachable host", "staged", "interrupted", "green", "replacement", "cut over", "release failed"} {
		t.Run(kind, func(t *testing.T) {
			old, peer := testFlyLaunchMachine("old"), testFlyLaunchMachine("web")
			old.Region, peer.Region = "xyz", "xyz"
			old.Config.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup] = "old"
			peer.Config.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup] = "web"
			peer.State = fly.MachineStateStopped
			md := testMachineDeploymentForSetMachines(t, "rolling", []*fly.Machine{old, peer}, nil)
			md.appConfig.PrimaryRegion = "xyz"
			md.excludeMachines = map[string]bool{peer.ID: true}
			md.updateOnly = true
			peer.Region = "ord"
			client := md.flapsClient.(*mock.FlapsClient)
			ctx, cancel := context.WithCancel(flapsutil.NewContextWithClient(withQuietIOStreams(t.Context()), client))
			defer cancel()
			peer.Version = "v1"
			peer.HostStatus = fly.HostStatusOk
			peer.LeaseNonce = "not ours"
			held := false
			var deletes, releases int
			releaseErr := errors.New("release failed")
			client.RefreshLeaseFunc = func(_ context.Context, _, id string, ttl *int, nonce string) (*fly.MachineLease, error) {
				require.Empty(t, nonce)
				require.Equal(t, peer.ID, id)
				if kind == "busy" {
					return nil, errors.New("leased by another deploy")
				}
				held = true
				until := time.Now().Add(time.Duration(*ttl) * time.Second)
				if kind == "expired" {
					until = time.Now().Add(-time.Second)
				}

				return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: "ours", Version: "v1", ExpiresAt: until.Unix()}}, nil
			}
			client.ReleaseLeaseFunc = func(cleanup context.Context, _, id, nonce string) error {
				require.NoError(t, cleanup.Err())
				require.Equal(t, peer.ID, id)
				require.Equal(t, "ours", nonce)
				releases++
				held = false
				if kind == "release failed" {
					return releaseErr
				}

				return nil
			}
			client.GetFunc = func(read context.Context, _, id string) (*fly.Machine, error) {
				require.Equal(t, peer.ID, id)
				_, bounded := read.Deadline()
				require.True(t, bounded)
				switch kind {
				case "cancelled":
					cancel()
				case "gone":
					return nil, flaps.ErrFlapsNotFound
				case "unmanaged":
					delete(peer.Config.Metadata, fly.MachineConfigMetadataKeyFlyPlatformVersion)
				case "temporary":
					peer.Config.AutoDestroy = true
				case "unconfirmed":
					return nil, context.DeadlineExceeded
				case "changed":
					peer.Version = "v2"
				case "archived":
					peer.State = fly.MachineStateArchived
				case "unknown host":
					peer.HostStatus = fly.HostStatusUnknown
				case "missing host":
					peer.HostStatus = ""
				case "unreachable host":
					peer.HostStatus = fly.HostStatusUnreachable
				case "staged":
					peer.Cordoned = true
					peer.Config.Metadata[stagedGroupKey] = "other"
				case "interrupted":
					peer.Cordoned = true
					peer.Config.Metadata[stagedGroupKey] = old.ID
				case "green", "cut over":
					peer.Cordoned = kind == "green"
					peer.Config.Metadata[flyctlBGLaunchIDMetadataKey] = "launch"
				case "replacement":
					peer.Cordoned = true
					peer.Config.Metadata[fly.MachineConfigMetadataKeyFlyReleaseId] = "current"
					peer.Config.Metadata[composeReplacementReleaseKey] = "current"
				}

				return peer, nil
			}
			stopped := errors.New("stop at first delete")
			client.DestroyFunc = func(call context.Context, _ string, in fly.RemoveMachineInput, nonce string) error {
				require.Equal(t, old.ID, in.ID)
				require.Empty(t, nonce, "the survivor grant must never be sent to the obsolete Machine")
				deletes++
				// A competing scale-down arrives after the final GET.
				if !held {
					peer.State = fly.MachineStateDestroyed
				}
				_, bounded := call.Deadline()
				assert.True(t, bounded)

				return stopped
			}
			require.NoError(t, md.setMachinesForDeployment(ctx))
			err := md.deployMachinesApp(ctx)
			require.NotEqual(t, fly.MachineStateDestroyed, peer.State, "competing removal succeeded during DELETE")
			require.False(t, held)
			require.Equal(t, "not ours", peer.LeaseNonce)
			if kind == "busy" {
				require.Zero(t, releases)
			} else {
				require.Equal(t, 1, releases)
			}
			switch kind {
			case "release failed":
				require.Equal(t, 1, deletes)
				require.ErrorIs(t, err, releaseErr)
				require.ErrorIs(t, err, stopped)
			case "kept", "cut over":
				require.Equal(t, 1, deletes)
				require.ErrorIs(t, err, stopped)
			case "cancelled":
				require.Zero(t, deletes)
				require.ErrorIs(t, err, context.Canceled)
			case "interrupted":
				require.Zero(t, deletes)
				require.ErrorContains(t, err, "Machine web was staged to replace old")
				require.Contains(t, flyerr.GetErrorSuggestion(err), "fly machine status")
				require.NotContains(t, flyerr.GetErrorSuggestion(err), "--process-groups")
			default:
				require.Zero(t, deletes)
				require.ErrorContains(t, err, "--update-only")
				require.Contains(t, flyerr.GetErrorSuggestion(err), "If both groups can run together")
			}
		})
	}
}

func TestUpdateOnlySurvivorAcrossDeletes(t *testing.T) {
	for _, kind := range []string{"renew", "busy first", "lost nonce", "lost version", "expired", "cancel", "slow renewal"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, b, peer := testFlyLaunchMachine("a"), testFlyLaunchMachine("b"), testFlyLaunchMachine("peer")
				a.Config.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup] = "old"
				b.Config.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup] = "old"
				peer.InstanceID = "v1" // Older GET responses use instance_id.
				peer.HostStatus = fly.HostStatusOk
				md := testMachineDeploymentForSetMachines(t, "rolling", []*fly.Machine{a, b, peer}, nil)
				md.updateOnly = true
				md.excludeMachines = map[string]bool{peer.ID: true}
				client := md.flapsClient.(*mock.FlapsClient)
				ctx, cancel := context.WithCancel(flapsutil.NewContextWithClient(withQuietIOStreams(t.Context()), client))
				defer cancel()
				require.NoError(t, md.setMachinesForDeployment(ctx))
				if kind == "busy first" {
					md.updateOnlySurvivors = append([]string{"busy"}, md.updateOnlySurvivors...)
				}
				var held bool
				var expiry time.Time
				var deletes, renewals, releases int
				client.RefreshLeaseFunc = func(call context.Context, _, id string, ttl *int, nonce string) (*fly.MachineLease, error) {
					if id == "busy" {
						return nil, errors.New("lease conflict")
					}
					require.Equal(t, peer.ID, id)
					version, granted := "v1", "ours"
					if held {
						require.Equal(t, "ours", nonce)
						require.NoError(t, call.Err())
						renewals++
						switch kind {
						case "lost nonce":
							granted = "someone-else"
						case "lost version":
							version = "v2"
						case "slow renewal":
							time.Sleep(time.Until(expiry) + time.Second)
						}
					} else {
						require.Empty(t, nonce)
						held = true
					}
					expiry = time.Now().Add(time.Duration(*ttl) * time.Second)

					return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: granted, Version: version, ExpiresAt: expiry.Unix()}}, nil
				}
				client.GetFunc = func(context.Context, string, string) (*fly.Machine, error) {
					require.True(t, held)

					return peer, nil
				}
				client.ReleaseLeaseFunc = func(cleanup context.Context, _, id, nonce string) error {
					require.NoError(t, cleanup.Err())
					require.Equal(t, peer.ID, id)
					require.Equal(t, "ours", nonce)
					held = false
					releases++

					return nil
				}
				client.DestroyFunc = func(call context.Context, _ string, in fly.RemoveMachineInput, _ string) error {
					require.True(t, held)
					require.NotEqual(t, peer.ID, in.ID)
					require.NoError(t, call.Err())
					deadline, ok := call.Deadline()
					require.True(t, ok && deadline.Before(expiry))
					deletes++
					if deletes == 1 {
						switch kind {
						case "expired":
							time.Sleep(time.Until(expiry) + time.Second)
						case "cancel":
							cancel()
						default:
							time.Sleep(35 * time.Second)
						}
					}

					return nil
				}
				err := md.deployMachinesApp(ctx)
				require.Equal(t, 1, releases)
				require.False(t, held)
				if kind == "renew" || kind == "busy first" {
					require.NoError(t, err)
					require.Equal(t, 1, renewals)
					require.Equal(t, 2, deletes)
				} else {
					require.Error(t, err)
					require.Equal(t, 1, deletes)
					if kind == "cancel" {
						require.ErrorIs(t, err, context.Canceled)
					}
				}
			})
		})
	}
}

func TestUpdateOnlyPartialCanary(t *testing.T) {
	m := testFlyLaunchMachine("partial")
	m.HostStatus = fly.HostStatusUnreachable
	m.IncompleteConfig, m.Config = m.Config, nil
	m.IncompleteConfig.Guest = &fly.MachineGuest{CPUs: 2, CPUKind: "shared", MemoryMB: 512}
	md := testMachineDeploymentForSetMachines(t, "canary", []*fly.Machine{m}, nil)
	md.updateOnly = true
	require.NoError(t, md.setMachinesForDeployment(t.Context()))
	require.Equal(t, m.IncompleteConfig.Guest, md.inferCanaryGuest("app"))
	require.Equal(t, md.machineGuest, md.inferCanaryGuest("worker"))
}
