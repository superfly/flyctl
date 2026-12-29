package machine

import (
	"maps"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
)

// httpPort exposes a service; services without ports are dropped.
var httpPort = []fly.MachinePort{{Port: fly.Pointer(80), Handlers: []string{"http"}}}

func TestDetermineMachineConfigForRun(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		initial  fly.MachineConfig
		interact bool
		check    func(t *testing.T, c *fly.MachineConfig)
	}{
		{
			name: "command from arguments, env and metadata merge",
			args: []string{"--env", "A=1", "--metadata", "team=growth", "--entrypoint", "/bin/sh -c", "nginx", "echo", "hi there"},
			initial: fly.MachineConfig{
				Env:      map[string]string{"KEEP": "yes", "A": "0"},
				Metadata: map[string]string{"owner": "me"},
			},
			check: func(t *testing.T, c *fly.MachineConfig) {
				require.Equal(t, []string{"echo", "hi there"}, c.Init.Cmd)
				require.Equal(t, []string{"/bin/sh", "-c"}, c.Init.Entrypoint)
				require.Equal(t, map[string]string{"KEEP": "yes", "A": "1"}, c.Env)
				require.Equal(t, map[string]string{"owner": "me", "team": "growth"}, c.Metadata)
				require.Nil(t, c.Restart, "a new machine without a schedule keeps the platform default restart policy")
			},
		},
		{
			name:     "interactive shell sleeps instead of running the image's command",
			args:     []string{"nginx"},
			interact: true,
			check: func(t *testing.T, c *fly.MachineConfig) {
				require.Equal(t, []string{"/bin/sleep", "inf"}, c.Init.Exec)
				require.Nil(t, c.Init.Cmd)
			},
		},
		{
			name: "scheduled machine restarts on failure",
			args: []string{"--schedule", "daily"},
			check: func(t *testing.T, c *fly.MachineConfig) {
				require.Equal(t, "daily", c.Schedule)
				require.Equal(t, &fly.MachineRestart{Policy: fly.MachineRestartPolicyOnFailure}, c.Restart)
			},
		},
		{
			name:    "auto-destroy needs restart policy no",
			initial: fly.MachineConfig{AutoDestroy: true},
			check: func(t *testing.T, c *fly.MachineConfig) {
				require.Equal(t, &fly.MachineRestart{Policy: fly.MachineRestartPolicyNo}, c.Restart)
			},
		},
		{
			name: "deprecated on-fail means on-failure",
			args: []string{"--restart", "on-fail"},
			check: func(t *testing.T, c *fly.MachineConfig) {
				require.Equal(t, &fly.MachineRestart{Policy: fly.MachineRestartPolicyOnFailure}, c.Restart)
			},
		},
		{
			name: "rootfs and swap",
			args: []string{"--rootfs-persist", "restart", "--rootfs-size", "2gb", "--swap-size", "512"},
			check: func(t *testing.T, c *fly.MachineConfig) {
				require.Equal(t, &fly.MachineRootfs{Persist: fly.MachinePersistRootfsRestart, SizeGB: 2}, c.Rootfs)
				require.Equal(t, 512, *c.Init.SwapSizeMB)
			},
		},
		{
			name: "dns registration and kernel args",
			args: []string{"--skip-dns-registration", "--kernel-arg", "quiet"},
			check: func(t *testing.T, c *fly.MachineConfig) {
				require.True(t, c.DNS.SkipRegistration)
				require.Equal(t, []string{"quiet"}, c.Guest.KernelArgs)
			},
		},
		{
			name: "autostop and autostart apply to every service and port the deprecated field",
			args: []string{"--autostop=suspend", "--autostart=false"},
			initial: fly.MachineConfig{
				DisableMachineAutostart: fly.Pointer(true),
				Services:                []fly.MachineService{{InternalPort: 8080, Ports: httpPort}, {InternalPort: 9090, Ports: httpPort}},
			},
			check: func(t *testing.T, c *fly.MachineConfig) {
				require.Nil(t, c.DisableMachineAutostart)
				for _, s := range c.Services {
					require.Equal(t, fly.MachineAutostopSuspend, *s.Autostop)
					require.False(t, *s.Autostart)
				}
			},
		},
		{
			name: "boolean autostop is still accepted",
			args: []string{"--autostop=false"},
			initial: fly.MachineConfig{
				Services: []fly.MachineService{{InternalPort: 8080, Ports: httpPort}},
			},
			check: func(t *testing.T, c *fly.MachineConfig) {
				require.Equal(t, fly.MachineAutostopOff, *c.Services[0].Autostop)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := flagContext(t, newRun(), tc.args...)
			initialEnv := maps.Clone(tc.initial.Env)
			c, err := determineMachineConfig(ctx, &determineMachineConfigInput{
				initialMachineConf: tc.initial,
				appName:            testApp,
				interact:           tc.interact,
			})
			require.NoError(t, err)
			tc.check(t, c)
			require.Equal(t, initialEnv, tc.initial.Env, "the initial config must not be modified")
		})
	}
}

func TestDetermineMachineConfigFileOverride(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("app", 0o700))
	require.NoError(t, os.WriteFile("data", []byte("repo"), 0o600))
	require.NoError(t, os.WriteFile("app/data", []byte("wrong"), 0o600))
	const machine = `{"files":[{"guest_path":"/config","local_path":"../missing"}],
		"containers":[{"name":"web","files":[{"guest_path":"/config","local_path":"data"}]}]}`
	require.NoError(t, os.WriteFile("app/machine.json", []byte(machine), 0o600))
	ctx := flagContext(t, newUpdate(), "--machine-config", "app/machine.json", "--file-local", "/config=app/data", "m1")
	m, err := determineMachineConfig(ctx, &determineMachineConfigInput{appName: testApp, updating: true})
	require.NoError(t, err)
	require.Equal(t, []*fly.File{{GuestPath: "/config", RawValue: new("d3Jvbmc=")}}, m.Files)
	require.Equal(t, "cmVwbw==", *m.Containers[0].Files[0].RawValue)
}

func TestDetermineMachineConfigDuplicateFileOverride(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("data", []byte("new"), 0o600))
	const machine = `{"files":[{"local_path":"missing"},{"guest_path":"/keep","secret_name":"KEEP"},
		{"guest_path":"/config","local_path":"missing"}]}`
	initial := fly.MachineConfig{Files: []*fly.File{{GuestPath: "/config", RawValue: new("b2xk")}}}
	keep := &fly.File{GuestPath: "/keep", SecretName: new("KEEP")}
	for _, path := range []string{"data", ""} {
		ctx := flagContext(t, newUpdate(), "--machine-config", machine, "--file-local", "/config="+path, "--file-local", "/absent=", "m1")
		m, err := determineMachineConfig(ctx, &determineMachineConfigInput{appName: testApp, updating: true, initialMachineConf: initial})
		require.NoError(t, err)
		if path == "" {
			require.Equal(t, []*fly.File{keep}, m.Files)
		} else {
			require.Equal(t, []*fly.File{{GuestPath: "/config", RawValue: new("bmV3")}, keep}, m.Files)
		}
	}
}

func TestDetermineMachineConfigExplicitFile(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("api", 0o700))
	require.NoError(t, os.Mkdir("shared", 0o700))
	require.NoError(t, os.WriteFile("settings", []byte("abc"), 0o600))
	require.NoError(t, os.WriteFile("shared/machine.json", []byte(`{"files":[{"guest_path":"/config","local_path":"settings"}]}`), 0o600))
	if err := os.Symlink("../shared/machine.json", "api/machine.json"); err != nil {
		t.Skipf("file symlink unavailable: %v", err)
	}
	ctx := flagContext(t, newUpdate(), "--machine-config", "api/machine.json", "m1")
	m, err := determineMachineConfig(ctx, &determineMachineConfigInput{appName: testApp, updating: true})
	require.NoError(t, err)
	require.Equal(t, []*fly.File{{GuestPath: "/config", RawValue: new("YWJj")}}, m.Files)
}

func TestDetermineMachineConfigPartialRename(t *testing.T) {
	initial := fly.MachineConfig{
		Files: []*fly.File{{GuestPath: "/old", RawValue: new("Zm9v"), Mode: 0o600}},
		Containers: []*fly.ContainerConfig{{
			Name: "web", Image: "nginx", ExtraEnv: map[string]string{"PORT": "80"},
			Files: []*fly.File{{GuestPath: "/old", SecretName: new("SETTINGS"), Mode: 0o640}},
		}},
	}
	for _, tc := range []struct {
		name, patch, image string
	}{
		{"rename", `{"name":"proxy"}`, "nginx"},
		{"rename with image", `{"name":"proxy","image":"nginx:latest"}`, "nginx:latest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := flagContext(t, newUpdate(), "--machine-config", `{"containers":[`+tc.patch+`]}`, "m1")
			m, err := determineMachineConfig(ctx, &determineMachineConfigInput{appName: testApp, updating: true, initialMachineConf: initial})
			require.NoError(t, err)
			require.Len(t, m.Containers, 1)
			c := m.Containers[0]
			require.Equal(t, "proxy", c.Name)
			require.Equal(t, tc.image, c.Image)
			require.Equal(t, initial.Containers[0].ExtraEnv, c.ExtraEnv)
			require.Equal(t, initial.Containers[0].Files, c.Files)
		})
	}
	t.Run("file paths", func(t *testing.T) {
		const patch = `{"files":[{"guest_path":"/new"}],"containers":[{"name":"web","files":[{"guest_path":"/new"}]}]}`
		ctx := flagContext(t, newUpdate(), "--machine-config", patch, "m1")
		m, err := determineMachineConfig(ctx, &determineMachineConfigInput{appName: testApp, updating: true, initialMachineConf: initial})
		require.NoError(t, err)
		require.Equal(t, []*fly.File{{GuestPath: "/new", RawValue: new("Zm9v"), Mode: 0o600}}, m.Files)
		require.Equal(t, []*fly.File{{GuestPath: "/new", SecretName: new("SETTINGS"), Mode: 0o640}}, m.Containers[0].Files)
	})
}

func TestDetermineMachineConfigForUpdateCommand(t *testing.T) {
	initial := fly.MachineConfig{
		Init:    fly.MachineInit{Cmd: []string{"old"}},
		Restart: &fly.MachineRestart{Policy: fly.MachineRestartPolicyAlways},
	}
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{nil, []string{"old"}},
		{[]string{"--command", "bin/rails server -b '0.0.0.0'"}, []string{"bin/rails", "server", "-b", "0.0.0.0"}},
		{[]string{"--command", "  "}, nil},
	} {
		ctx := flagContext(t, newUpdate(), append(tc.args, "m1")...)
		c, err := determineMachineConfig(ctx, &determineMachineConfigInput{initialMachineConf: initial, appName: testApp, updating: true})
		require.NoError(t, err)
		require.Equal(t, tc.want, c.Init.Cmd, "args %q", tc.args)
		require.Equal(t, initial.Restart, c.Restart, "an update keeps the existing restart policy")
	}

	ctx := flagContext(t, newUpdate(), "--command", `"unterminated`, "m1")
	_, err := determineMachineConfig(ctx, &determineMachineConfigInput{initialMachineConf: initial, appName: testApp, updating: true})
	require.ErrorContains(t, err, "invalid command")
}

func TestDetermineMachineConfigContainers(t *testing.T) {
	initial := fly.MachineConfig{Containers: []*fly.ContainerConfig{{Name: "sidecar"}, {Name: "app"}}}

	ctx := flagContext(t, newRun(), "--container", "nope")
	_, err := determineMachineConfig(ctx, &determineMachineConfigInput{initialMachineConf: initial, appName: testApp})
	require.EqualError(t, err, `container "nope" not found`)
}

func TestDetermineMachineConfigRejectsBadFlags(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--restart", "sometimes"}, "invalid restart provided"},
		{[]string{"--rootfs-persist", "forever"}, "invalid rootfs-persist value"},
		{[]string{"--rootfs-size", "lots"}, "invalid rootfs size"},
		{[]string{"--swap-size", "0"}, "--swap-size must be greater than zero"},
		{[]string{"--swap-size", "huge"}, "invalid swap size"},
		{[]string{"--env", "NOEQUALS"}, "invalid key/value pairs specified for flag env"},
		{[]string{"--metadata", "NOEQUALS"}, "invalid key/value pairs specified for flag metadata"},
		{[]string{"--entrypoint", `"unterminated`}, "invalid entrypoint"},
		{[]string{"--autostop=sometimes"}, `invalid autostop value "sometimes"`},
	} {
		ctx := flagContext(t, newRun(), tc.args...)
		_, err := determineMachineConfig(ctx, &determineMachineConfigInput{
			initialMachineConf: fly.MachineConfig{Services: []fly.MachineService{{InternalPort: 80, Ports: httpPort}}},
			appName:            testApp,
		})
		require.Error(t, err, "args %q", tc.args)
		require.ErrorContains(t, err, tc.want, "args %q", tc.args)
	}
}

func TestDetermineMachineConfigRenameWithNewSibling(t *testing.T) {
	initial := fly.MachineConfig{
		Files: []*fly.File{{GuestPath: "/old", RawValue: new("YWJj"), Mode: 0o755}},
		Containers: []*fly.ContainerConfig{{
			Name: "web", Image: "nginx", ExtraEnv: map[string]string{"PORT": "8080"},
			Files: []*fly.File{{GuestPath: "/config", RawValue: new("YWJj"), Mode: 0o600}},
		}},
	}
	for _, tc := range []struct {
		file, contents string
		mode           uint32
	}{
		{`{"mode":420}`, "YWJj", 0o644},
		{`{"guest_path":"/config","mode":420}`, "YWJj", 0o644},
		{`{"guest_path":"/config","raw_value":"Yg=="}`, "Yg==", 0o600},
		{`{"guest_path":"/config","raw_value":"Yg==","mode":0}`, "Yg==", 0},
	} {
		patch := `{
			"files":[{"guest_path":"/renamed","raw_value":"Yg=="},{"guest_path":"/new","raw_value":"YQ=="}],
			"containers":[{"name":"proxy","image":"nginx:v2","files":[` + tc.file + `]}, {"name":"db","image":"postgres"}]
		}`
		ctx := flagContext(t, newUpdate(), "--machine-config", patch, "m1")
		m, err := determineMachineConfig(ctx, &determineMachineConfigInput{
			appName: testApp, updating: true, initialMachineConf: initial,
		})
		require.NoError(t, err)
		require.Len(t, m.Files, 2)
		require.Equal(t, &fly.File{GuestPath: "/renamed", RawValue: new("Yg=="), Mode: 0o755}, m.Files[0])
		require.Equal(t, &fly.File{GuestPath: "/new", RawValue: new("YQ==")}, m.Files[1])
		require.Len(t, m.Containers, 2)
		require.Equal(t, "nginx:v2", m.Containers[0].Image)
		require.Equal(t, "8080", m.Containers[0].ExtraEnv["PORT"])
		require.Equal(t, []*fly.File{{GuestPath: "/config", RawValue: &tc.contents, Mode: tc.mode}}, m.Containers[0].Files, tc.file)
		require.Equal(t, &fly.ContainerConfig{Name: "db", Image: "postgres"}, m.Containers[1])
	}
}

func TestDetermineMachineConfigAmbiguousUpdate(t *testing.T) {
	files := []*fly.File{
		{GuestPath: "/old", RawValue: new("Zm9v"), Mode: 0o600},
		{GuestPath: "/b", SecretName: new("B")},
	}
	initial := fly.MachineConfig{
		Files: files,
		Containers: []*fly.ContainerConfig{
			{Name: "web", Image: "nginx", ExtraEnv: map[string]string{"PORT": "80"}, Files: files},
			{Name: "worker", Image: "jobs"},
		},
	}
	const movedFiles = `[{"guest_path":"/b"},{"guest_path":"/new"},{"guest_path":"/extra","raw_value":"WA=="}]`
	for _, patch := range []string{
		`{"containers":[{"name":"worker","image":"jobs"},{"image":"redis"},{"name":"db","image":"postgres"}]}`,
		`{"containers":[{"name":"worker","image":"jobs"},{"name":"proxy","image":"new","files":[{"raw_value":"YQ=="}]},{"name":"db","image":"postgres"}]}`,
		`{"containers":[{"name":"worker"},{"name":"proxy"},{"name":"db","image":"postgres"}]}`,
		`{"containers":[{"name":"worker","image":"jobs"},{"name":"proxy"},{"name":"db","image":"postgres"}]}`,
		`{"containers":[{"name":"worker","image":"jobs"},{"name":"proxy","image":"new"},{"image":"postgres"}]}`,
		`{"containers":[{"name":"worker","image":"jobs"},{"name":"proxy","image":"new","files":[{"guest_path":"/old"}]},{"name":"db","image":"postgres"}]}`,
		`{"containers":[{"name":"db","image":"postgres"},{"name":"proxy","image":"new"},{"name":"worker"}]}`,
		`{"containers":[{"name":"db","image":"postgres"},{"name":"worker"},{"name":"proxy"}]}`,
		`{"files":[{"guest_path":"/extra","raw_value":"WA=="},{"guest_path":"/b"},{"guest_path":"/new"}]}`,
		`{"files":` + movedFiles + `}`,
		`{"containers":[{"name":"web","files":` + movedFiles + `},{"name":"worker"}]}`,
	} {
		ctx := flagContext(t, newUpdate(), "--machine-config", patch, "m1")
		m, err := determineMachineConfig(ctx, &determineMachineConfigInput{appName: testApp, updating: true, initialMachineConf: initial})
		require.ErrorContains(t, err, "separate updates", patch)
		require.Nil(t, m)
	}
}

func TestDetermineMachineConfigReplaceFilesAfterReorder(t *testing.T) {
	files := []*fly.File{
		{GuestPath: "/a", SecretName: new("OLD"), Mode: 0o755},
		{GuestPath: "/b", RawValue: new("Yg=="), Mode: 0o600},
		{GuestPath: "/c", SecretName: new("C"), Mode: 0o640},
	}
	initial := fly.MachineConfig{
		Files:      files,
		Containers: []*fly.ContainerConfig{{Name: "web", Image: "nginx", Files: files}},
	}
	// Both lists drop /a. The new /d must not inherit /a's mode even when
	// it lands in the same slot. Retained paths keep omitted fields.
	const patch = `{
		"files":[{"guest_path":"/b","raw_value":"Qg=="},{"guest_path":"/c","raw_value":"Qw=="},
		         {"guest_path":"/d","raw_value":"RA=="},{"guest_path":"/e","raw_value":"RQ=="}],
		"containers":[{"name":"web","files":[
			{"guest_path":"/d","raw_value":"RA=="},{"guest_path":"/c"},
			{"guest_path":"/b","mode":0},{"guest_path":"/e","secret_name":"E"}
		]}]
	}`
	ctx := flagContext(t, newUpdate(), "--machine-config", patch, "m1")
	m, err := determineMachineConfig(ctx, &determineMachineConfigInput{appName: testApp, updating: true, initialMachineConf: initial})
	require.NoError(t, err)
	require.Equal(t, []*fly.File{
		{GuestPath: "/b", RawValue: new("Qg=="), Mode: 0o600},
		{GuestPath: "/c", RawValue: new("Qw=="), Mode: 0o640},
		{GuestPath: "/d", RawValue: new("RA==")},
		{GuestPath: "/e", RawValue: new("RQ==")},
	}, m.Files)
	require.Len(t, m.Containers, 1)
	require.Equal(t, []*fly.File{
		{GuestPath: "/d", RawValue: new("RA==")},
		{GuestPath: "/c", SecretName: new("C"), Mode: 0o640},
		{GuestPath: "/b", RawValue: new("Yg==")},
		{GuestPath: "/e", SecretName: new("E")},
	}, m.Containers[0].Files)
}

func TestDetermineMachineConfigReplaceContainersAfterReorder(t *testing.T) {
	initial := fly.MachineConfig{Containers: []*fly.ContainerConfig{
		{Name: "web", Image: "nginx", ExtraEnv: map[string]string{"PORT": "80"},
			Files: []*fly.File{{GuestPath: "/old", SecretName: new("OLD")}}},
		{Name: "worker", Image: "jobs", ExtraEnv: map[string]string{"QUEUE": "mail"},
			Files: []*fly.File{{GuestPath: "/kept", SecretName: new("WORKER"), Mode: 0o600}}},
	}}
	const patch = `{"containers":[
		{"name":"worker","image":"jobs:2","files":[{"guest_path":"/kept"}]},
		{"name":"cache","image":"redis:7","files":[{"guest_path":"/config","raw_value":"YQ=="}]},
		{"name":"db","image":"postgres:17","files":[]}
	]}`
	ctx := flagContext(t, newUpdate(), "--machine-config", patch, "m1")
	m, err := determineMachineConfig(ctx, &determineMachineConfigInput{appName: testApp, updating: true, initialMachineConf: initial})
	require.NoError(t, err)
	require.Equal(t, []*fly.ContainerConfig{
		{Name: "worker", Image: "jobs:2", ExtraEnv: map[string]string{"QUEUE": "mail"},
			Files: []*fly.File{{GuestPath: "/kept", SecretName: new("WORKER"), Mode: 0o600}}},
		{Name: "cache", Image: "redis:7", Files: []*fly.File{{GuestPath: "/config", RawValue: new("YQ==")}}},
		{Name: "db", Image: "postgres:17", Files: []*fly.File{}},
	}, m.Containers)
}

func TestDetermineMachineConfigEqualLengthReplacements(t *testing.T) {
	initial := fly.MachineConfig{
		Files: []*fly.File{
			{GuestPath: "/a", RawValue: new("YQ=="), Mode: 0o755},
			{GuestPath: "/b", RawValue: new("Yg=="), Mode: 0o600},
		},
		Containers: []*fly.ContainerConfig{
			{Name: "web", Image: "nginx", ExtraEnv: map[string]string{"PORT": "80"},
				Files: []*fly.File{{GuestPath: "/site.txt", RawValue: new("d2Vi")}}},
			{Name: "worker", Image: "jobs", ExtraEnv: map[string]string{"QUEUE": "mail"}},
		},
	}
	// Dropping one entry and adding another after a reorder is still a
	// replacement when the new entry supplies its own image or file source.
	const patch = `{
		"files":[{"guest_path":"/b"},{"guest_path":"/d","raw_value":"RA=="}],
		"containers":[{"name":"worker","image":"jobs:2","files":[]},{"name":"cache","image":"redis:7"}]
	}`
	ctx := flagContext(t, newUpdate(), "--machine-config", patch, "m1")
	m, err := determineMachineConfig(ctx, &determineMachineConfigInput{appName: testApp, updating: true, initialMachineConf: initial})
	require.NoError(t, err)
	t.Run("files", func(t *testing.T) {
		require.Equal(t, []*fly.File{
			{GuestPath: "/b", RawValue: new("Yg=="), Mode: 0o600},
			{GuestPath: "/d", RawValue: new("RA==")},
		}, m.Files)
	})
	t.Run("containers", func(t *testing.T) {
		require.Equal(t, []*fly.ContainerConfig{
			{Name: "worker", Image: "jobs:2", ExtraEnv: map[string]string{"QUEUE": "mail"}, Files: []*fly.File{}},
			{Name: "cache", Image: "redis:7"},
		}, m.Containers)
	})
}

func TestDetermineMachineConfigKeepImageWhenSiblingsMove(t *testing.T) {
	initial := fly.MachineConfig{Containers: []*fly.ContainerConfig{
		{Name: "web", Image: "nginx:1"},
		{Name: "worker", Image: "jobs:1"},
		{Name: "cache", Image: "redis:6"},
	}}
	const emptyImage = `{"containers":[
		{"name":"web","image":""},
		{"name":"cache","image":"redis:7"},
		{"name":"db","image":"postgres:17"}
	]}`
	input := &determineMachineConfigInput{appName: testApp, updating: true, initialMachineConf: initial}
	ctx := flagContext(t, newUpdate(), "--machine-config", emptyImage, "m1")
	_, err := determineMachineConfig(ctx, input)
	require.ErrorContains(t, err, "ambiguous rename")

	const patch = `{"containers":[
		{"name":"web"},
		{"name":"cache","image":"redis:7"},
		{"name":"db","image":"postgres:17"}
	]}`
	ctx = flagContext(t, newUpdate(), "--machine-config", patch, "m1")
	m, err := determineMachineConfig(ctx, input)
	require.NoError(t, err)
	require.Equal(t, []*fly.ContainerConfig{
		{Name: "web", Image: "nginx:1"},
		{Name: "cache", Image: "redis:7"},
		{Name: "db", Image: "postgres:17"},
	}, m.Containers)
}

func TestMachineConfigImageOverride(t *testing.T) {
	for _, tc := range []struct {
		name, target, patch, selected string
	}{
		{"explicit", "cache", `[{"name":"worker","image":"jobs:2"},{"name":"cache"}]`, "cache"},
		{"app by default", "", `[{"name":"worker","image":"jobs:2"},{"name":"app"}]`, "app"},
		{"first by default", "", `[{"name":"cache"},{"name":"web","image":"nginx:2"}]`, "cache"},
		{"append", "db", `[{"name":"web"},{"name":"cache","image":"redis:7"},{"name":"db"}]`, "db"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := fly.MachineConfig{Containers: []*fly.ContainerConfig{
				{Name: "web", Image: "nginx:1", ExtraEnv: map[string]string{"PORT": "80"},
					Files: []*fly.File{{GuestPath: "/site.txt", RawValue: new("d2Vi")}}},
				{Name: "worker", Image: "jobs:1", ExtraEnv: map[string]string{"QUEUE": "mail"}},
			}}
			ctx := flagContext(t, newUpdate(), "--machine-config", `{"containers":`+tc.patch+`}`, "--container", tc.target, "m1")
			target, err := applyMachineConfig(ctx, &m, nil, true)
			require.NoError(t, err)
			require.Equal(t, &fly.ContainerConfig{Name: tc.selected}, target)
		})
	}
}

func TestMachineConfigImageOnlyCoversSelectedContainer(t *testing.T) {
	for _, tc := range []struct {
		patch    string
		hasImage bool
	}{
		{`[{"name":"worker","image":"jobs:2"},{"name":"cache","image":""}]`, false},
		{`[{"name":"web"},{"name":"cache"},{"name":"db","image":""}]`, true},
		{`[{"name":"web"},{"name":"cache","image":"redis:7"},{"name":"db"}]`, true},
	} {
		m := fly.MachineConfig{Containers: []*fly.ContainerConfig{{Name: "web", Image: "nginx"}, {Name: "worker", Image: "jobs"}}}
		ctx := flagContext(t, newUpdate(), "--machine-config", `{"containers":`+tc.patch+`}`, "--container", "cache", "m1")
		_, err := applyMachineConfig(ctx, &m, nil, tc.hasImage)
		require.ErrorContains(t, err, "ambiguous rename")
	}
}
