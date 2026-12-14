package deploy

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/helpers"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/terminal"
)

func makeTerminalLoggerQuiet(tb testing.TB) {
	originalLogger := terminal.DefaultLogger
	terminal.DefaultLogger = logger.New(os.Stdout, logger.Error, true)

	tb.Cleanup(func() {
		terminal.DefaultLogger = originalLogger
	})
}

func TestLaunchInputForUpdate(t *testing.T) {
	makeTerminalLoggerQuiet(t)

	t.Run("Basic", testLaunchInputForBasic)
	t.Run("HostStatusUnreachable", testLaunchInputForUpdateHostStatusUnreachable)
	t.Run("HostStatusUnreachableWithDedicationID", testLaunchInputForUpdateHostStatusUnreachableWithDedicationID)
	t.Run("Mounts", testLaunchInputForOnMounts)
	t.Run("MountsAndAutoResize", testLaunchInputForOnMountsAndAutoResize)
	t.Run("UpdateKeepUnmanagedFields", testLaunchInputForUpdateKeepUnmanagedFields)
	t.Run("UpdateClearStandbysWithServices", testLaunchInputForUpdateClearStandbysWithServices)
	t.Run("LaunchFiles", testLaunchInputForLaunchFiles)
	t.Run("LaunchFiles", testLaunchInputForUpdateFiles)
	t.Run("ImageConfigSubstitution", testUpdateContainerImageConfig)
}

func TestDeployMonorepoFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.MkdirAll("repo/api/shared", 0o700))
	require.NoError(t, os.MkdirAll("repo/shared", 0o700))
	require.NoError(t, os.WriteFile("repo/shared/config", []byte("repo"), 0o600))
	require.NoError(t, os.WriteFile("repo/api/shared/config", []byte("wrong"), 0o600))
	require.NoError(t, os.WriteFile("outside", []byte("override"), 0o600))

	for _, tc := range []struct {
		name, source, flag, want string
		reject                   bool
	}{
		{"shared", "shared/config", "", "cmVwbw==", false},
		{"explicit override", "../outside", "/config=../outside", "b3ZlcnJpZGU=", false},
		{"inline JSON", "", "/config=../outside", "b3ZlcnJpZGU=", false},
		{"different guest", "../outside", "/other=../outside", "", true},
		{"remove", "../outside", "/config=", "", false},
		{"remove inline JSON", "", "/config=", "", false},
		{"duplicate guest", "duplicate", "/config=../outside", "b3ZlcnJpZGU=", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(".")
			data := "app = 'sample'\n[[files]]\nguest_path = '/config'\nlocal_path = '" + tc.source + "'\n"
			switch tc.source {
			case "":
				data = `app = 'sample'
machine_config = '{"files":[{"guest_path":"/config","local_path":"../outside"}]}'`
			case "duplicate":
				data += "[[files]]\nguest_path = '/config'\nlocal_path = '../outside'\n"
			}
			require.NoError(t, os.WriteFile("repo/api/fly.toml", []byte(data), 0o600))
			args := []string{"repo", "--config", "api/fly.toml"}
			if tc.flag != "" {
				args = append(args, "--file-local", tc.flag)
			}
			cmd := New()
			require.NoError(t, cmd.ParseFlags(args))
			ctx := flag.NewContext(t.Context(), cmd.Flags())
			ctx = logger.NewContext(ctx, logger.New(os.Stderr, logger.NoLogLevel, false))
			ctx, err := command.ChangeWorkingDirectoryToFirstArgIfPresent(ctx)
			require.NoError(t, err)
			ctx, err = command.LoadAppConfigIfPresent(ctx)
			require.NoError(t, err)
			err, details := appconfig.ConfigFromContext(ctx).Validate(ctx)
			require.NoError(t, err, details)
			files, err := command.FilesFromCommand(ctx)
			require.NoError(t, err)
			cfg, err := determineAppConfigForMachines(ctx, MachineDeploymentArgs{Files: files})
			if tc.reject {
				require.ErrorContains(t, err, "project file")

				return
			}
			require.NoError(t, err)
			md, err := stabMachineDeployment(cfg)
			require.NoError(t, err)
			input, err := md.launchInputForLaunch("app", nil)
			require.NoError(t, err)
			if tc.want == "" {
				require.Empty(t, input.Config.Files)

				return
			}
			require.Equal(t, []*fly.File{{GuestPath: "/config", RawValue: &tc.want}}, input.Config.Files)
		})
	}
}

func TestDeploySymlinkedDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.MkdirAll("repo/app", 0o700))
	if err := os.Symlink("repo", "alias"); err != nil {
		t.Skipf("directory symlink unavailable: %v", err)
	}
	settings := filepath.Join(dir, "alias", "app", "settings")
	require.NoError(t, os.WriteFile("repo/app/settings", []byte("ok"), 0o600))
	conf := "app='sample'\n[build.compose]\n[[files]]\nguest_path='/top'\nlocal_path='" + settings + "'\n"
	require.NoError(t, os.WriteFile("repo/app/fly.toml", []byte(conf), 0o600))
	require.NoError(t, os.WriteFile("repo/app/compose.yaml", []byte("services:\n  web:\n    image: example\n    volumes: ['"+settings+":/config']\n"), 0o600))
	cmd := New()
	require.NoError(t, cmd.ParseFlags([]string{"alias/app"}))
	ctx := flag.NewContext(t.Context(), cmd.Flags())
	ctx = logger.NewContext(ctx, logger.New(os.Stderr, logger.NoLogLevel, false))
	ctx, err := command.ChangeWorkingDirectoryToFirstArgIfPresent(ctx)
	require.NoError(t, err)
	ctx, err = command.LoadAppConfigIfPresent(ctx)
	require.NoError(t, err)
	err, details := appconfig.ConfigFromContext(ctx).Validate(ctx)
	require.NoError(t, err, details)
	var buf bytes.Buffer
	require.NoError(t, NewManifest("sample", appconfig.ConfigFromContext(ctx), MachineDeploymentArgs{}).Encode(&buf))
	saved, err := manifestFromReader(&buf)
	require.NoError(t, err)
	for _, cfg := range []*appconfig.Config{appconfig.ConfigFromContext(ctx), saved.Config} {
		cfg, err := determineAppConfigForMachines(appconfig.WithConfig(ctx, cfg), MachineDeploymentArgs{})
		require.NoError(t, err)
		m, err := cfg.ToMachineConfig("app", nil)
		require.NoError(t, err)
		require.Len(t, m.Containers, 1)
		require.Equal(t, "example", m.Containers[0].Image)
		require.Equal(t, []*fly.File{{GuestPath: "/top", RawValue: new("b2s=")}}, m.Files)
		require.Equal(t, []*fly.File{{GuestPath: "/config", RawValue: new("b2s=")}}, m.Containers[0].Files)
	}
}

func TestLaunchInputProjectFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "project")
	require.NoError(t, os.Mkdir(dir, 0o700))
	t.Chdir(dir)
	require.NoError(t, os.WriteFile("../other", []byte("outside"), 0o600))
	path := filepath.Join(dir, "settings")
	require.NoError(t, os.WriteFile(path, []byte("one"), 0o600))
	cfg := &appconfig.Config{
		AppName:       "my-cool-app",
		MachineConfig: `{"containers":[{"name":"app","files":[{"guest_path":"/config","local_path":"settings"}]}]}`,
	}
	cfg.SetConfigFilePath(filepath.Join(dir, "fly.toml"))
	md, err := stabMachineDeployment(cfg)
	require.NoError(t, err)
	launch, err := md.launchInputForLaunch("app", nil)
	require.NoError(t, err)
	require.Equal(t, "b25l", *launch.Config.Containers[0].Files[0].RawValue)
	// A deploy replaces declared container files, unlike a partial machine update.
	launch.Config.Containers[0].Files[0].Mode = 0o600
	original := &fly.Machine{ID: "ab1234567890", Config: launch.Config, HostStatus: fly.HostStatusOk, State: fly.MachineStateStarted}
	require.NoError(t, os.WriteFile(path, []byte("two"), 0o600))
	update, err := md.launchInputForUpdate(original)
	require.NoError(t, err)
	require.Equal(t, "dHdv", *update.Config.Containers[0].Files[0].RawValue)
	require.Zero(t, update.Config.Containers[0].Files[0].Mode)
	cfg.MachineConfig = `{"containers":[{"name":"app","files":[{"guest_path":"/config"}]}]}`
	update, err = md.launchInputForUpdate(original)
	require.NoError(t, err)
	require.Equal(t, &fly.File{GuestPath: "/config"}, update.Config.Containers[0].Files[0])

	// A previous raw value must not mask an invalid new local path.
	cfg.MachineConfig = `{"containers":[{"name":"app","files":[{"guest_path":"/config","local_path":"../other"}]}]}`
	update, err = md.launchInputForUpdate(original)
	require.ErrorContains(t, err, "project file")
	require.Nil(t, update)
	restart, err := md.launchInputForRestart(original)
	require.NoError(t, err)
	require.Equal(t, "b25l", *restart.Config.Containers[0].Files[0].RawValue)
}

// Test the basic flow of launching, restarting and updating a machine for default process group
func testLaunchInputForBasic(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{
		AppName:       "my-cool-app",
		PrimaryRegion: "scl",
		Env: map[string]string{
			"OTHER": "value",
		},
	})
	require.NoError(t, err)
	md.releaseId = "release_id"
	md.releaseVersion = 3

	// Launch a new machine
	want := &fly.LaunchMachineInput{
		Region: "scl",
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
				"fly_release_id":       "release_id",
				"fly_release_version":  "3",
				"fly_flyctl_version":   buildinfo.Version().String(),
			},
		},
		MinSecretsVersion: nil,
	}
	li, err := md.launchInputForLaunch("", nil)
	require.NoError(t, err)
	assert.Equal(t, want, li)

	// Restart the machine
	// Restarting the machine should change only the release id and version
	md.appConfig.Env["NOT_SET_ON_RESTART_ONLY"] = "true"
	md.img = "super/globe"
	md.releaseId = "new_release_id"
	md.releaseVersion = 4

	origMachineRaw := &fly.Machine{
		ID:         "ab1234567890",
		Region:     li.Region,
		Config:     helpers.Clone(li.Config),
		HostStatus: fly.HostStatusOk,
		State:      fly.MachineStateStarted,
	}
	// also must preserve any user's added metadata except for known fly metadata keys
	origMachineRaw.Config.Metadata["user-added-me"] = "keep it"
	origMachineRaw.Config.Metadata["fly-managed-postgres"] = "removes me"

	want.ID = origMachineRaw.ID
	want.Config.Metadata["fly_release_id"] = "new_release_id"
	want.Config.Metadata["fly_release_version"] = "4"
	want.Config.Metadata["user-added-me"] = "keep it"
	li, err = md.launchInputForRestart(origMachineRaw)
	assert.NoError(t, err)
	assert.Equal(t, want, li)

	// Now updating the machines must include changes to appConfig
	origMachineRaw = &fly.Machine{
		ID:         li.ID,
		Region:     li.Region,
		Config:     helpers.Clone(li.Config),
		HostStatus: fly.HostStatusOk,
		State:      fly.MachineStateStarted,
	}
	want.Config.Image = "super/globe"
	want.Config.Env["NOT_SET_ON_RESTART_ONLY"] = "true"
	li, err = md.launchInputForUpdate(origMachineRaw)
	require.NoError(t, err)
	assert.Equal(t, want, li)
}

// Test machines on unreachable hosts
func testLaunchInputForUpdateHostStatusUnreachable(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{
		AppName:       "my-cool-app",
		PrimaryRegion: "scl",
		Env: map[string]string{
			"OTHER": "value",
		},
	})
	assert.NoError(t, err)

	li, err := md.launchInputForUpdate(&fly.Machine{
		ID:     "ab1234567890",
		Region: "ord",
		Config: &fly.MachineConfig{
			Metadata: map[string]string{"fly_process_group": "app"},
		},
		HostStatus: fly.HostStatusUnreachable,
	})
	require.NoError(t, err)
	require.True(t, li.RequiresReplacement)
	require.Equal(t, li.Region, "ord")

	// A replacement can't reuse the same volume unless the host is healthy.
	md.appConfig.Mounts = []appconfig.Mount{{Source: "data", Destination: "/data"}}
	for _, status := range []fly.HostStatus{fly.HostStatusUnknown, fly.HostStatusUnreachable} {
		t.Run(string(status), func(t *testing.T) {
			input, err := md.launchInputForUpdate(&fly.Machine{
				ID:         "ab1234567890",
				HostStatus: status,
				IncompleteConfig: &fly.MachineConfig{
					Mounts: []fly.MachineMount{{Volume: "vol_attached", Path: "/data", Name: "data"}},
				},
			})
			require.Nil(t, input)
			require.ErrorContains(t, err, `host status "`+string(status)+`"`)
			advice := flyerr.GetErrorSuggestion(err)
			require.Contains(t, advice, "fly machine status ab1234567890 -a my-cool-app")
			if status == fly.HostStatusUnknown {
				require.Contains(t, advice, "Fly couldn't determine whether the host is reachable. This may be temporary")
				require.NotContains(t, advice, "If you can't wait for the host to recover")
			} else {
				require.Contains(t, advice, "If you can't wait for the host to recover, use a snapshot or an existing fork only if it contains the data you need")
				require.NotContains(t, advice, "couldn't determine whether the host is reachable")
			}
			require.Contains(t, advice, "fly volumes snapshots list vol_attached -a my-cool-app --json")
			require.Contains(t, advice, "check `created_at` for snapshots with status `created`")
			require.Contains(t, advice, "Restoring a snapshot excludes writes made after it was taken")
			require.Contains(t, advice, "If you need newer data or have no usable copy, keep the original Machine and volume and contact Fly Support before replacing either")
			require.Contains(t, advice, "An empty volume contains none of the original data")
			require.Contains(t, advice, "https://docs.fly.io/apps/trouble-host-unavailable#apps-with-one-machine-and-an-attached-volume")
		})
	}

	// Defensive/future behavior: normal deploy validation currently rejects changing
	// an attached volume's name before launch inputs are built. If this helper is
	// reached directly, the replacement must still ask flaps to select by name.
	li, err = md.launchInputForUpdate(&fly.Machine{
		ID: "ab1234567890",
		IncompleteConfig: &fly.MachineConfig{
			Mounts: []fly.MachineMount{{Volume: "vol_attached", Path: "/data", Name: "replace-me-because-i-m-different-fly-toml"}},
		},
		HostStatus: fly.HostStatusUnreachable,
	})
	require.NoError(t, err)
	require.True(t, li.RequiresReplacement)
	require.Equal(t, li.Config.Mounts, []fly.MachineMount{{Path: "/data", Volume: "data", Name: "data"}})
}

// Regression for a nil pointer dereference: deploying an app with a
// host_dedication_id set while one of its machines is on an unreachable host
// (so Config is nil) used to panic.
func testLaunchInputForUpdateHostStatusUnreachableWithDedicationID(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{
		AppName:          "my-cool-app",
		PrimaryRegion:    "scl",
		HostDedicationID: "host-a",
	})
	require.NoError(t, err)

	li, err := md.launchInputForUpdate(&fly.Machine{
		ID:     "ab1234567890",
		Region: "ord",
		IncompleteConfig: &fly.MachineConfig{
			Metadata: map[string]string{"fly_process_group": "app"},
		},
		HostStatus: fly.HostStatusUnreachable,
	})
	require.NoError(t, err)
	require.True(t, li.RequiresReplacement)
	require.Equal(t, "ord", li.Region)
}

// Test Mounts
func testLaunchInputForOnMounts(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{
		Mounts: []appconfig.Mount{{Source: "data", Destination: "/data"}},
	})
	assert.NoError(t, err)
	// New machine must ask flaps to select an available volume by name.
	li, err := md.launchInputForLaunch("", nil)
	require.NoError(t, err)
	require.NotEmpty(t, li.Config.Mounts)
	assert.Equal(t, fly.MachineMount{Volume: "data", Path: "/data", Name: "data"}, li.Config.Mounts[0])

	// The machine already has a volume that matches fly.toml [mounts] section
	li, err = md.launchInputForUpdate(&fly.Machine{
		ID: "ab1234567890",
		Config: &fly.MachineConfig{
			Mounts: []fly.MachineMount{{Volume: "vol_attached", Path: "/data", Name: "data"}},
		},
		HostStatus: fly.HostStatusOk,
	})
	require.NoError(t, err)
	require.NotEmpty(t, li.Config.Mounts)
	assert.Equal(t, "ab1234567890", li.ID)
	assert.False(t, li.RequiresReplacement)
	assert.Equal(t, fly.MachineMount{Volume: "vol_attached", Path: "/data", Name: "data"}, li.Config.Mounts[0])

	// Update a machine with volume attached on a different path
	li, err = md.launchInputForUpdate(&fly.Machine{
		ID: "ab1234567890",
		Config: &fly.MachineConfig{
			Mounts: []fly.MachineMount{{Volume: "vol_attached", Path: "/update-me", Name: "data"}},
		},
		HostStatus: fly.HostStatusOk,
	})
	require.NoError(t, err)
	require.NotEmpty(t, li.Config.Mounts)
	assert.Equal(t, "ab1234567890", li.ID)
	assert.False(t, li.RequiresReplacement)
	assert.Equal(t, fly.MachineMount{Volume: "vol_attached", Path: "/data", Name: "data"}, li.Config.Mounts[0])

	// Updating a machine with an existing unnamed mount must keep the original mount as much as possible
	li, err = md.launchInputForUpdate(&fly.Machine{
		ID: "ab1234567890",
		Config: &fly.MachineConfig{
			Mounts: []fly.MachineMount{{Volume: "vol_attached", Path: "/keep-me"}},
		},
		HostStatus: fly.HostStatusOk,
	})
	require.NoError(t, err)
	require.NotEmpty(t, li.Config.Mounts)
	assert.Equal(t, "ab1234567890", li.ID)
	assert.False(t, li.RequiresReplacement)
	assert.Equal(t, fly.MachineMount{Volume: "vol_attached", Path: "/keep-me"}, li.Config.Mounts[0])

	// Updating a machine whose volume name doesn't match fly.toml's mount section must replace the machine altogether
	li, err = md.launchInputForUpdate(&fly.Machine{
		ID: "ab1234567890",
		Config: &fly.MachineConfig{
			Mounts: []fly.MachineMount{{Volume: "vol_attached", Path: "/replace-me", Name: "replace-me"}},
		},
		HostStatus: fly.HostStatusOk,
	})
	require.NoError(t, err)
	require.NotEmpty(t, li.Config.Mounts)
	assert.Equal(t, "ab1234567890", li.ID)
	assert.True(t, li.RequiresReplacement)
	assert.Equal(t, fly.MachineMount{Volume: "data", Path: "/data", Name: "data"}, li.Config.Mounts[0])

	// Updating a machine with an attached volume should trigger a replacement if fly.toml doesn't define one.
	md.appConfig.Mounts = nil
	li, err = md.launchInputForUpdate(&fly.Machine{
		ID: "ab1234567890",
		Config: &fly.MachineConfig{
			Mounts: []fly.MachineMount{{Volume: "vol_attached", Path: "/replace-me", Name: "replace-me"}},
		},
		HostStatus: fly.HostStatusOk,
	})
	require.NoError(t, err)
	assert.Equal(t, "ab1234567890", li.ID)
	assert.True(t, li.RequiresReplacement)
	assert.Empty(t, li.Config.Mounts)
}

// test mounts with auto volume resize
func testLaunchInputForOnMountsAndAutoResize(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{
		Mounts: []appconfig.Mount{{
			Source:                  "data",
			Destination:             "/data",
			AutoExtendSizeThreshold: 80,
			AutoExtendSizeIncrement: "3GB",
			AutoExtendSizeLimit:     "100GB",
		}},
	})
	assert.NoError(t, err)
	// New machine must ask flaps to select an available volume by name.
	li, err := md.launchInputForLaunch("", nil)
	require.NoError(t, err)
	require.NotEmpty(t, li.Config.Mounts)
	assert.Equal(t, fly.MachineMount{
		Volume:                 "data",
		Path:                   "/data",
		Name:                   "data",
		ExtendThresholdPercent: 80,
		AddSizeGb:              3,
		SizeGbLimit:            100,
	}, li.Config.Mounts[0])

	// The machine already has a volume that matches fly.toml [mounts] section
	// confirm new extend configs will be added
	li, err = md.launchInputForUpdate(&fly.Machine{
		ID: "ab1234567890",
		Config: &fly.MachineConfig{
			Mounts: []fly.MachineMount{{
				Volume:                 "vol_attached",
				Path:                   "/data",
				Name:                   "data",
				ExtendThresholdPercent: 90,
				AddSizeGb:              5,
				SizeGbLimit:            200,
			}},
		},
		HostStatus: fly.HostStatusOk,
	})
	require.NoError(t, err)
	require.NotEmpty(t, li.Config.Mounts)
	assert.Equal(t, "ab1234567890", li.ID)
	assert.Equal(t, fly.MachineMount{
		Volume:                 "vol_attached",
		Path:                   "/data",
		Name:                   "data",
		ExtendThresholdPercent: 80,
		AddSizeGb:              3,
		SizeGbLimit:            100,
	}, li.Config.Mounts[0])

	// Update a machine with volume attached on a different path
	li, err = md.launchInputForUpdate(&fly.Machine{
		ID: "ab1234567890",
		Config: &fly.MachineConfig{
			Mounts: []fly.MachineMount{{
				Volume:                 "vol_attached",
				Path:                   "/update-me",
				Name:                   "data",
				ExtendThresholdPercent: 90,
				AddSizeGb:              5,
				SizeGbLimit:            200,
			}},
		},
		HostStatus: fly.HostStatusOk,
	})
	require.NoError(t, err)
	require.NotEmpty(t, li.Config.Mounts)
	assert.Equal(t, "ab1234567890", li.ID)
	assert.Equal(t, fly.MachineMount{
		Volume:                 "vol_attached",
		Path:                   "/data",
		Name:                   "data",
		ExtendThresholdPercent: 80,
		AddSizeGb:              3,
		SizeGbLimit:            100,
	}, li.Config.Mounts[0])

	// Updating a machine with an existing unnamed mount must keep the original mount as much as possible
	li, err = md.launchInputForUpdate(&fly.Machine{
		ID: "ab1234567890",
		Config: &fly.MachineConfig{
			Mounts: []fly.MachineMount{{
				Volume:                 "vol_attached",
				Path:                   "/keep-me",
				ExtendThresholdPercent: 90,
				AddSizeGb:              5,
				SizeGbLimit:            200,
			}},
		},
		HostStatus: fly.HostStatusOk,
	})
	require.NoError(t, err)
	require.NotEmpty(t, li.Config.Mounts)
	assert.Equal(t, "ab1234567890", li.ID)
	assert.Equal(t, fly.MachineMount{
		Volume:                 "vol_attached",
		Path:                   "/keep-me",
		ExtendThresholdPercent: 80,
		AddSizeGb:              3,
		SizeGbLimit:            100,
	}, li.Config.Mounts[0])

	// Updating a machine whose volume name doesn't match fly.toml's mount section must replace the machine altogether
	li, err = md.launchInputForUpdate(&fly.Machine{
		ID: "ab1234567890",
		Config: &fly.MachineConfig{
			Mounts: []fly.MachineMount{{Volume: "vol_attached", Path: "/replace-me", Name: "replace-me"}},
		},
		HostStatus: fly.HostStatusOk,
	})
	require.NoError(t, err)
	require.NotEmpty(t, li.Config.Mounts)
	assert.Equal(t, "ab1234567890", li.ID)
	assert.True(t, li.RequiresReplacement)
	assert.Equal(t, fly.MachineMount{
		Volume:                 "data",
		Path:                   "/data",
		Name:                   "data",
		ExtendThresholdPercent: 80,
		AddSizeGb:              3,
		SizeGbLimit:            100,
	}, li.Config.Mounts[0])

	// Updating a machine with an attached volume should trigger a replacement if fly.toml doesn't define one.
	md.appConfig.Mounts = nil
	li, err = md.launchInputForUpdate(&fly.Machine{
		ID: "ab1234567890",
		Config: &fly.MachineConfig{
			Mounts: []fly.MachineMount{{
				Volume:                 "vol_attached",
				Path:                   "/replace-me",
				Name:                   "replace-me",
				ExtendThresholdPercent: 90,
				AddSizeGb:              5,
				SizeGbLimit:            200,
			}},
		},
		HostStatus: fly.HostStatusOk,
	})
	require.NoError(t, err)
	assert.Equal(t, "ab1234567890", li.ID)
	assert.True(t, li.RequiresReplacement)
	assert.Empty(t, li.Config.Mounts)
}

// Test restart or updating a machine propagates fields not under fly.toml control
func testLaunchInputForUpdateKeepUnmanagedFields(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{
		AppName:       "my-cool-app",
		PrimaryRegion: "scl",
	})
	require.NoError(t, err)
	md.releaseId = "release_id"
	md.releaseVersion = 3

	origMachineRaw := &fly.Machine{
		ID:     "ab1234567890",
		Region: "ord",
		Config: &fly.MachineConfig{
			Schedule:    "24/7",
			AutoDestroy: true,
			Guest: &fly.MachineGuest{
				CPUKind: "other",
			},
			DNS: &fly.DNSConfig{
				SkipRegistration: true,
			},
			Processes: []fly.MachineProcess{{
				CmdOverride: []string{"foo"},
			}},
		},
		HostStatus: fly.HostStatusOk,
	}
	li, err := md.launchInputForUpdate(origMachineRaw)
	require.NoError(t, err)
	assert.Equal(t, "ab1234567890", li.ID)
	assert.Equal(t, "ord", li.Region)
	assert.Equal(t, "24/7", li.Config.Schedule)
	assert.Equal(t, true, li.Config.AutoDestroy)
	assert.Equal(t, &fly.MachineGuest{CPUKind: "other"}, li.Config.Guest)
	assert.Equal(t, &fly.DNSConfig{SkipRegistration: true}, li.Config.DNS)
	assert.Equal(t, []fly.MachineProcess{{CmdOverride: []string{"foo"}}}, li.Config.Processes)

	li, err = md.launchInputForRestart(origMachineRaw)
	assert.NoError(t, err)
	assert.Equal(t, "ab1234567890", li.ID)
	assert.Equal(t, "ord", li.Region)
	assert.Equal(t, "24/7", li.Config.Schedule)
	assert.Equal(t, true, li.Config.AutoDestroy)
	assert.Equal(t, &fly.MachineGuest{CPUKind: "other"}, li.Config.Guest)
	assert.Equal(t, &fly.DNSConfig{SkipRegistration: true}, li.Config.DNS)
	assert.Equal(t, []fly.MachineProcess{{CmdOverride: []string{"foo"}}}, li.Config.Processes)
}

// Check that standby machines with services have their standbys list
// cleared.
func testLaunchInputForUpdateClearStandbysWithServices(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{
		AppName:       "my-cool-app",
		PrimaryRegion: "scl",
		HTTPService: &appconfig.HTTPService{
			InternalPort: 8080,
		},
	})
	require.NoError(t, err)

	li, err := md.launchInputForUpdate(&fly.Machine{
		ID:     "ab1234567890",
		Region: "scl",
		Config: &fly.MachineConfig{
			Standbys: []string{"xy0987654321"},
		},
		HostStatus: fly.HostStatusOk,
	})
	require.NoError(t, err)

	assert.Equal(t, 0, len(li.Config.Standbys))
}

func testLaunchInputForLaunchFiles(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{
		AppName:       "my-files-app",
		PrimaryRegion: "atl",
		MergedFiles: []*fly.File{
			{
				GuestPath: "/path/to/hello.txt",
				RawValue:  new("aGVsbG8gd29ybGQK"),
			},
		},
	})
	require.NoError(t, err)
	md.releaseId = "release_id"
	md.releaseVersion = 3

	// Launch a new machine
	want := &fly.LaunchMachineInput{
		Region: "atl",
		Config: &fly.MachineConfig{
			Env: map[string]string{
				"PRIMARY_REGION":    "atl",
				"FLY_PROCESS_GROUP": "app",
			},
			Image: "super/balloon",
			Metadata: map[string]string{
				"fly_platform_version": "v2",
				"fly_process_group":    "app",
				"fly_release_id":       "release_id",
				"fly_release_version":  "3",
				"fly_flyctl_version":   buildinfo.Version().String(),
			},
			Files: []*fly.File{
				{
					GuestPath: "/path/to/hello.txt",
					RawValue:  new("aGVsbG8gd29ybGQK"),
				},
			},
		},
		MinSecretsVersion: nil,
	}
	li, err := md.launchInputForLaunch("", nil)
	require.NoError(t, err)
	assert.Equal(t, want, li)
}

func testLaunchInputForUpdateFiles(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{
		AppName:       "my-files-app",
		PrimaryRegion: "atl",
		MergedFiles: []*fly.File{
			{
				GuestPath:  "/path/to/config/yaml",
				SecretName: new("SECRET_CONFIG"),
			},
			{
				GuestPath: "/path/to/hello.txt",
				RawValue:  new("Z29vZGJ5ZQo="),
			},
		},
	})
	require.NoError(t, err)

	li, err := md.launchInputForUpdate(&fly.Machine{
		HostStatus: fly.HostStatusOk,
		Config: &fly.MachineConfig{
			Files: []*fly.File{
				{
					GuestPath: "/path/to/hello.txt",
					RawValue:  new("aGVsbG8gd29ybGQK"),
				},
				{
					GuestPath: "/path/to/be/deleted",
					RawValue:  new("ZGVsZXRlIG1lCg=="),
				},
			},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "/path/to/config/yaml", li.Config.Files[0].GuestPath)
	assert.Equal(t, "SECRET_CONFIG", *li.Config.Files[0].SecretName)
	assert.Equal(t, "/path/to/hello.txt", li.Config.Files[1].GuestPath)
	assert.Equal(t, "Z29vZGJ5ZQo=", *li.Config.Files[1].RawValue)
}

func testUpdateContainerImageConfig(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{
		AppName:       "my-cool-app",
		PrimaryRegion: "scl",
	})
	require.NoError(t, err)

	// Test top-level files image_config substitution
	mConfig := &fly.MachineConfig{
		Image: "registry.fly.io/myapp:deploy-1234",
		Files: []*fly.File{
			{
				GuestPath:   "/app/image.json",
				ImageConfig: new("."),
			},
			{
				GuestPath:   "/app/other.json",
				ImageConfig: new("nginx:latest"),
			},
			{
				GuestPath: "/app/raw.txt",
				RawValue:  new("aGVsbG8="),
			},
		},
	}
	err = md.updateContainerImage(mConfig)
	require.NoError(t, err)
	assert.Equal(t, "registry.fly.io/myapp:deploy-1234", *mConfig.Files[0].ImageConfig)
	assert.Equal(t, "nginx:latest", *mConfig.Files[1].ImageConfig)
	assert.Nil(t, mConfig.Files[2].ImageConfig)

	// Test container-level files image_config substitution
	mConfig = &fly.MachineConfig{
		Image: "registry.fly.io/myapp:deploy-5678",
		Containers: []*fly.ContainerConfig{
			{
				Name:  "app",
				Image: ".",
				Files: []*fly.File{
					{
						GuestPath:   "/app/image.json",
						ImageConfig: new("."),
					},
					{
						GuestPath:   "/app/sidecar.json",
						ImageConfig: new("redis:7"),
					},
				},
			},
			{
				Name:  "sidecar",
				Image: "nginx:latest",
				Files: []*fly.File{
					{
						GuestPath:   "/etc/config.json",
						ImageConfig: new("."),
					},
				},
			},
		},
	}
	err = md.updateContainerImage(mConfig)
	require.NoError(t, err)
	// Container image substitution
	assert.Equal(t, "registry.fly.io/myapp:deploy-5678", mConfig.Containers[0].Image)
	assert.Equal(t, "nginx:latest", mConfig.Containers[1].Image)
	// File image_config substitution
	assert.Equal(t, "registry.fly.io/myapp:deploy-5678", *mConfig.Containers[0].Files[0].ImageConfig)
	assert.Equal(t, "redis:7", *mConfig.Containers[0].Files[1].ImageConfig)
	assert.Equal(t, "registry.fly.io/myapp:deploy-5678", *mConfig.Containers[1].Files[0].ImageConfig)
}

func TestDeployPartialVMSize(t *testing.T) {
	makeTerminalLoggerQuiet(t)
	vm := &appconfig.Compute{MachineGuest: &fly.MachineGuest{CPUKind: "shared", CPUs: 2}, Memory: "512mb"}
	md, err := stabMachineDeployment(&appconfig.Config{AppName: "test", Compute: []*appconfig.Compute{vm}})
	require.NoError(t, err)
	md.overrideCPUs, md.overrideMemoryMB = 8, 2048
	launch, err := md.launchInputForLaunch("app", nil)
	require.NoError(t, err)
	require.Equal(t, &fly.MachineGuest{CPUKind: "shared", CPUs: 8, MemoryMB: 2048}, launch.Config.Guest)

	vm.CPUs, vm.Memory = 0, ""
	machine := &fly.Machine{HostStatus: fly.HostStatusOk, Config: launch.Config}
	md.overrideCPUs, md.overrideMemoryMB = 0, 0
	update, err := md.launchInputForUpdate(machine)
	require.NoError(t, err)
	require.Equal(t, launch.Config.Guest, update.Config.Guest)

	md.overrideMemoryMB = 3072
	update, err = md.launchInputForUpdate(machine)
	require.NoError(t, err)
	require.Equal(t, &fly.MachineGuest{CPUKind: "shared", CPUs: 8, MemoryMB: 3072}, update.Config.Guest)

	// TOML can still manage memory independently of the CPU flag.
	vm.Memory = "1gb"
	md.overrideCPUs, md.overrideMemoryMB = 4, 0
	update, err = md.launchInputForUpdate(machine)
	require.NoError(t, err)
	require.Equal(t, &fly.MachineGuest{CPUKind: "shared", CPUs: 4, MemoryMB: 1024}, update.Config.Guest)

	vm.Memory, vm.Size = "", "shared-cpu-1x"
	md.overrideCPUs = 0
	update, err = md.launchInputForUpdate(machine)
	require.NoError(t, err)
	require.Equal(t, &fly.MachineGuest{CPUKind: "shared", CPUs: 1, MemoryMB: 256}, update.Config.Guest)
	require.Equal(t, 8, machine.Config.Guest.CPUs)
	require.Equal(t, 2048, machine.Config.Guest.MemoryMB)
}

func TestCanaryInheritsPartialVMSize(t *testing.T) {
	vm := &appconfig.Compute{MachineGuest: &fly.MachineGuest{CPUKind: "shared"}}
	md, err := stabMachineDeployment(&appconfig.Config{AppName: "test", Compute: []*appconfig.Compute{vm}})
	require.NoError(t, err)
	md.machineGuest = fly.MachinePresets[fly.DefaultVMSize]
	existing := &fly.Machine{
		ID: "machine", HostStatus: fly.HostStatusOk,
		Config: &fly.MachineConfig{
			Guest:    &fly.MachineGuest{CPUKind: "shared", CPUs: 8, MemoryMB: 2048},
			Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "app"},
		},
	}
	ios, _, _, _ := iostreams.Test()
	md.machineSet = machine.NewMachineSet(nil, ios, "test", []*fly.Machine{existing}, true)
	canary, err := md.launchInputForLaunch("app", md.inferCanaryGuest("app"))
	require.NoError(t, err)
	update, err := md.launchInputForUpdate(existing)
	require.NoError(t, err)
	require.Equal(t, existing.Config.Guest, canary.Config.Guest)
	require.Equal(t, update.Config.Guest, canary.Config.Guest)

	// Unspecified non-sizing fields are cleared even when CPU and memory match.
	md.machineGuest = &fly.MachineGuest{CPUKind: "shared", CPUs: 8, MemoryMB: 2048}
	existing.Config.Guest.MaxMemoryMB = 4096
	canary, err = md.launchInputForLaunch("app", md.inferCanaryGuest("app"))
	require.NoError(t, err)
	require.Equal(t, md.machineGuest, canary.Config.Guest)
}
