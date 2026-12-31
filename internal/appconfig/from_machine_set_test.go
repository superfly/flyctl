package appconfig

import (
	"encoding/base64"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/shlex"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/iostreams"
)

func TestQuotePosixWords(t *testing.T) {
	type test struct {
		input    []string
		expected []string
	}
	tests := []test{
		{input: []string{
			"nginx", "-g", "daemon off;",
		}, expected: []string{
			"nginx", "-g", "'daemon off;'",
		}},
		{input: []string{
			"",
		}, expected: []string{
			"",
		}},
		{input: []string{
			"/app",
		}, expected: []string{
			"/app",
		}},
		{input: []string{
			"bundle", "exec", "rake", "db:migrate",
		}, expected: []string{
			"bundle", "exec", "rake", "db:migrate",
		}},
		{input: []string{
			"/release_cmd.sh", "foo", "bar", "baz", "123", "--six=seven",
		}, expected: []string{
			"/release_cmd.sh", "foo", "bar", "baz", "123", "'--six=seven'",
		}},
		{input: []string{
			"echo", "hi there",
		}, expected: []string{
			"echo", `"hi there"`,
		}},
	}
	for _, tc := range tests {
		result := quotePosixWords(tc.input)
		require.EqualValues(t, tc.expected, result)
	}
}

// The saved command is split with shlex again on the next deploy.
func TestQuotePosixWordsRoundTrip(t *testing.T) {
	for _, words := range [][]string{
		{"sh", "-c", "echo 'hello world'"},
		{"echo", "it's"},
		{"sh", "-c", `echo "$HOME" 'a\b'`},
		{"redis-server", "--save", "", "--appendonly", "yes"},
	} {
		got, err := shlex.Split(strings.Join(quotePosixWords(words), " "))
		require.NoError(t, err)
		require.Equal(t, words, got)
	}
}

func TestCacheDiskFromMachine(t *testing.T) {
	for _, tc := range []struct {
		name    string
		disk    *fly.MachineCacheDrive
		want    []CacheDisk
		warning bool
	}{
		{"mounted", &fly.MachineCacheDrive{SizeMB: 1024, Path: "/cache"}, []CacheDisk{{Size: "1024mib", Path: "/cache"}}, false},
		{"raw", &fly.MachineCacheDrive{SizeMB: 1024}, nil, true},
		{"disabled", &fly.MachineCacheDrive{}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ios, _, _, _ := iostreams.Test()
			m := machine.NewLeasableMachine(nil, ios, "test", &fly.Machine{ID: "abc", Config: &fly.MachineConfig{CacheDrive: tc.disk}}, false)
			cfg, warning := fromAppAndOneMachine(t.Context(), "test", m, &processGroupInfo{})
			require.Equal(t, tc.want, cfg.CacheDisks)
			if tc.warning {
				require.Contains(t, warning, "raw cache disk")
				require.Contains(t, warning, "will remove it")
			} else {
				require.Empty(t, warning)
			}
		})
	}
}

func TestProcessGroupsFromMachineSetPortRange(t *testing.T) {
	ios, _, _, _ := iostreams.Test()
	newMachine := func(id string, port fly.MachinePort) *fly.Machine {
		service := fly.MachineService{Protocol: "udp", InternalPort: 5000, Ports: []fly.MachinePort{port}}

		return &fly.Machine{ID: id, Config: &fly.MachineConfig{Services: []fly.MachineService{service}}}
	}
	single := fly.MachinePort{Port: new(80)}
	portRange := fly.MachinePort{StartPort: new(5000), EndPort: new(5010)}
	ms := machine.NewMachineSet(nil, ios, "test", []*fly.Machine{
		newMachine("a", single),
		newMachine("b", single),
		newMachine("c", portRange),
	}, false)

	groups, warning := processGroupsFromMachineSet(t.Context(), ms)

	require.Len(t, groups.services, 1)
	require.Contains(t, warning, "udp:5000-5010 -> 5000")
}

// Settings that fly.toml can hold must survive saving the configuration of
// existing Machines and deploying it again.
func TestFromAppAndMachineSetKeepsMachineSettings(t *testing.T) {
	ios, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), ios)
	encode := func(content string) *string { return new(base64.StdEncoding.EncodeToString([]byte(content))) }
	original := &fly.MachineConfig{
		Init: fly.MachineInit{
			Entrypoint: []string{"/bin/tini", "--"},
			Exec:       []string{"/app/server", "--name", "two words"},
			Cmd:        []string{"serve"},
			SwapSizeMB: new(512),
		},
		Restart:    &fly.MachineRestart{Policy: fly.MachineRestartPolicyOnFailure, MaxRetries: 7},
		StopConfig: &fly.StopConfig{Signal: new("SIGTERM"), Timeout: fly.MustParseDuration("90s")},
		Files: []*fly.File{
			{GuestPath: "/etc/app.conf", RawValue: encode("a = 1\n\n[b]\nc = \"d\"\n")},
			{GuestPath: "/etc/large", RawValue: encode(strings.Repeat("a = 1\n", 12000))},
			{GuestPath: "/etc/key", SecretName: new("KEY")},
			{GuestPath: "/etc/app.yaml", RawValue: encode("a:\n  - b\nc:\n  d: 1\n\n\n")},
		},
		Mounts: []fly.MachineMount{{
			Name: "data", Path: "/data", ExtendThresholdPercent: 80, AddSizeGb: 3, SizeGbLimit: 50,
		}},
		Services: []fly.MachineService{{
			Protocol: "tcp", InternalPort: 8080,
			Checks: []fly.MachineServiceCheck{
				{Type: new("tcp"), GracePeriod: fly.MustParseDuration("45s")},
				{Type: new("http"), HTTPPath: new("/up"), GracePeriod: fly.MustParseDuration("2m")},
			},
		}},
	}
	ms := machine.NewMachineSet(nil, ios, "test", []*fly.Machine{{ID: "abc", Config: original}}, false)

	saved, warnings, err := FromAppAndMachineSet(ctx, "test", ms)
	require.NoError(t, err)
	require.Empty(t, warnings)

	for _, name := range []string{"fly.toml", "fly.json", "fly.yaml"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), name)
			require.NoError(t, saved.WriteToFile(path))
			cfg, err := LoadConfig(path)
			require.NoError(t, err)
			require.NoError(t, cfg.MergeFiles(nil))
			got, err := cfg.ToMachineConfig(cfg.DefaultProcessName(), nil)
			require.NoError(t, err)

			require.Equal(t, original.Init, got.Init)
			require.Equal(t, original.Restart, got.Restart)
			require.Equal(t, original.StopConfig, got.StopConfig)
			require.Equal(t, original.Files, got.Files)
			require.Equal(t, original.Mounts, got.Mounts)
			require.Len(t, got.Services, 1)
			require.Len(t, got.Services[0].Checks, 2)
			require.Equal(t, fly.MustParseDuration("45s"), got.Services[0].Checks[0].GracePeriod)
			require.Equal(t, fly.MustParseDuration("2m"), got.Services[0].Checks[1].GracePeriod)
		})
	}
}

func TestFilesFromMachine(t *testing.T) {
	encode := func(content string) *string { return new(base64.StdEncoding.EncodeToString([]byte(content))) }
	for _, tc := range []struct {
		name string
		file *fly.File
		want []File
	}{
		{"text", &fly.File{GuestPath: "/f", RawValue: encode("héllo\n")}, []File{{GuestPath: "/f", RawValue: "héllo\n"}}},
		{"secret", &fly.File{GuestPath: "/f", SecretName: new("KEY")}, []File{{GuestPath: "/f", SecretName: "KEY"}}},
		{"binary", &fly.File{GuestPath: "/f", RawValue: encode("\xff\x00")}, nil},
		{"empty", &fly.File{GuestPath: "/f", RawValue: encode("")}, nil},
		{"invalid encoding", &fly.File{GuestPath: "/f", RawValue: new("???")}, nil},
		{"image config", &fly.File{GuestPath: "/f", ImageConfig: new("app")}, nil},
		{"mode", &fly.File{GuestPath: "/f", RawValue: encode("x"), Mode: 0o600}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ios, _, _, _ := iostreams.Test()
			m := machine.NewLeasableMachine(nil, ios, "test", &fly.Machine{ID: "abc", Config: &fly.MachineConfig{Files: []*fly.File{tc.file}}}, false)
			cfg, warning := fromAppAndOneMachine(t.Context(), "test", m, &processGroupInfo{})
			require.Equal(t, tc.want, cfg.Files)
			if tc.want == nil {
				require.Contains(t, warning, "/f that cannot be represented")
			} else {
				require.Empty(t, warning)
			}
		})
	}
}

func TestFromAppAndMachineSetWarnsAboutContainerFiles(t *testing.T) {
	ios, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), ios)
	raw := base64.StdEncoding.EncodeToString([]byte("private text"))
	m := &fly.Machine{ID: "abc", Config: &fly.MachineConfig{
		Files: []*fly.File{{GuestPath: "/top", SecretName: new("TOP")}},
		Containers: []*fly.ContainerConfig{
			nil,
			{Name: "app", Files: []*fly.File{nil, {GuestPath: "/config", RawValue: &raw}}},
			{Name: "proxy", Files: []*fly.File{
				{GuestPath: "/config", SecretName: new("PRIVATE_KEY")},
				{GuestPath: "/image", ImageConfig: new("private-image")},
			}},
		},
	}}
	ms := machine.NewMachineSet(nil, ios, "test", []*fly.Machine{m}, false)

	saved, warnings, err := FromAppAndMachineSet(ctx, "test", ms)
	require.NoError(t, err)
	require.Equal(t, []File{{GuestPath: "/top", SecretName: "TOP"}}, saved.Files)
	require.Equal(t, 3, strings.Count(warnings, "WARNING [files]"))
	require.Contains(t, warnings, `"/config" in container "app" on Machine abc`)
	require.Contains(t, warnings, `"/config" in container "proxy" on Machine abc`)
	require.Contains(t, warnings, `"/image" in container "proxy" on Machine abc`)
	for _, hidden := range []string{raw, "private text", "PRIVATE_KEY", "private-image"} {
		require.NotContains(t, warnings, hidden)
	}
}

// A saved configuration must stay valid, so auto-extend settings that fly.toml
// does not accept are left out with a warning.
func TestAutoExtendFromMachine(t *testing.T) {
	plain := Mount{Source: "data", Destination: "/data"}
	for _, tc := range []struct {
		name  string
		mount fly.MachineMount
		want  Mount
		warns bool
	}{
		{"none", fly.MachineMount{}, plain, false},
		{"all", fly.MachineMount{ExtendThresholdPercent: 80, AddSizeGb: 3, SizeGbLimit: 50}, Mount{
			Source: "data", Destination: "/data", AutoExtendSizeThreshold: 80, AutoExtendSizeIncrement: "3GB", AutoExtendSizeLimit: "50GB",
		}, false},
		{"no limit", fly.MachineMount{ExtendThresholdPercent: 80, AddSizeGb: 3}, Mount{
			Source: "data", Destination: "/data", AutoExtendSizeThreshold: 80, AutoExtendSizeIncrement: "3GB",
		}, false},
		{"percent", fly.MachineMount{ExtendThresholdPercent: 80, AddSizePercent: 10}, plain, true},
		{"percent and size", fly.MachineMount{ExtendThresholdPercent: 80, AddSizePercent: 10, AddSizeGb: 3}, plain, true},
		{"threshold only", fly.MachineMount{ExtendThresholdPercent: 80}, plain, true},
		{"limit too large", fly.MachineMount{ExtendThresholdPercent: 80, AddSizeGb: 3, SizeGbLimit: 600}, plain, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ios, _, _, _ := iostreams.Test()
			tc.mount.Name, tc.mount.Path = "data", "/data"
			m := machine.NewLeasableMachine(nil, ios, "test", &fly.Machine{ID: "abc", Config: &fly.MachineConfig{Mounts: []fly.MachineMount{tc.mount}}}, false)
			cfg, warning := fromAppAndOneMachine(t.Context(), "test", m, &processGroupInfo{})
			require.Equal(t, []Mount{tc.want}, cfg.Mounts)
			if tc.warns {
				require.Contains(t, warning, "auto-extend settings that cannot be represented")
			} else {
				require.Empty(t, warning)
			}
			_, err := cfg.validateMounts()
			require.NoError(t, err)
		})
	}
}

func TestRestartFromMachine(t *testing.T) {
	for _, tc := range []struct {
		restart *fly.MachineRestart
		want    []Restart
		warning string
	}{
		{&fly.MachineRestart{Policy: fly.MachineRestartPolicyAlways}, []Restart{{Policy: RestartPolicyAlways}}, ""},
		{&fly.MachineRestart{Policy: fly.MachineRestartPolicyNo}, []Restart{{Policy: RestartPolicyNever}}, ""},
		{&fly.MachineRestart{}, nil, ""},
		{&fly.MachineRestart{Policy: "spot-price"}, nil, `restart policy "spot-price" that cannot be represented`},
	} {
		t.Run(string(tc.restart.Policy), func(t *testing.T) {
			ios, _, _, _ := iostreams.Test()
			m := machine.NewLeasableMachine(nil, ios, "test", &fly.Machine{ID: "abc", Config: &fly.MachineConfig{Restart: tc.restart}}, false)
			cfg, warning := fromAppAndOneMachine(t.Context(), "test", m, &processGroupInfo{})
			require.Equal(t, tc.want, cfg.Restart)
			if tc.warning == "" {
				require.Empty(t, warning)
			} else {
				require.Contains(t, warning, tc.warning)
			}
		})
	}
}

func TestFromAppAndMachineSetChoosesMatchingSettings(t *testing.T) {
	web := func(id string, swap int) *fly.Machine {
		return &fly.Machine{ID: id, Config: &fly.MachineConfig{
			Init:     fly.MachineInit{Cmd: []string{"serve"}, SwapSizeMB: &swap},
			Services: []fly.MachineService{{Protocol: "tcp", InternalPort: 8080}},
		}}
	}
	for _, tc := range []struct {
		name, warning, detail string
		cmd                   []string
		port                  int
	}{
		{"different command", "Machine IDs that were not saved to fly.toml", "no CMD override", nil, 8080},
		{"different services", "Machine IDs with different services", "tcp internal port 9090", []string{"serve"}, 9090},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ios, _, _, _ := iostreams.Test()
			ctx := iostreams.NewContext(t.Context(), ios)
			// The workers agree on all their settings, while each web Machine
			// has a different swap size. Exec would override the web command.
			worker := func(id string) *fly.Machine {
				m := web(id, 256)
				m.Config.Init.Cmd = tc.cmd
				m.Config.Init.Exec = []string{"/worker"}
				m.Config.Services[0].InternalPort = tc.port

				return m
			}
			ms := machine.NewMachineSet(nil, ios, "test", []*fly.Machine{
				web("web1", 128), web("web2", 256), web("web3", 512), worker("worker1"), worker("worker2"),
			}, false)
			saved, warnings, err := FromAppAndMachineSet(ctx, "test", ms)
			require.NoError(t, err)
			path := filepath.Join(t.TempDir(), "fly.toml")
			require.NoError(t, saved.WriteToFile(path))
			cfg, err := LoadConfig(path)
			require.NoError(t, err)
			got, err := cfg.ToMachineConfig(cfg.DefaultProcessName(), nil)
			require.NoError(t, err)
			require.Equal(t, []string{"serve"}, got.Init.Cmd)
			require.Empty(t, got.Init.Exec)
			require.NotNil(t, got.Init.SwapSizeMB)
			require.Contains(t, []int{128, 256, 512}, *got.Init.SwapSizeMB)
			require.Len(t, got.Services, 1)
			require.Equal(t, 8080, got.Services[0].InternalPort)
			require.Contains(t, warnings, tc.warning+": worker1, worker2")
			require.Contains(t, warnings, tc.detail)
			require.Contains(t, warnings, "/worker")
		})
	}
}

func TestFromAppAndMachineSetShowsWhatWillChange(t *testing.T) {
	ios, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), ios)
	encode := func(content string) *string { return new(base64.StdEncoding.EncodeToString([]byte(content))) }
	newMachine := func(id, token, content string) *fly.Machine {
		return &fly.Machine{ID: id, Config: &fly.MachineConfig{
			Env: map[string]string{"TOKEN": token},
			Files: []*fly.File{
				{GuestPath: "/long", RawValue: encode(strings.Repeat("a = 1\n", 300))},
				{GuestPath: "/short", RawValue: encode(content)},
			},
		}}
	}
	ms := machine.NewMachineSet(nil, ios, "test", []*fly.Machine{
		newMachine("m1", "one", "b = 2\n"),
		newMachine("m2", "one", "b = 2\n"),
		newMachine("m3", "two", "b = 3\n"),
	}, false)

	saved, warnings, err := FromAppAndMachineSet(ctx, "test", ms)
	require.NoError(t, err)
	require.Equal(t, "b = 2\n", saved.Files[1].RawValue)
	for _, want := range []string{"Machine m3", "TOKEN = 'one'", "TOKEN = 'two'", "/short"} {
		require.Contains(t, warnings, want)
	}
	for _, hidden := range []string{"a = 1", "b = 2", "b = 3", "raw_value", "/long"} {
		require.NotContains(t, warnings, hidden)
	}
}

func TestFromAppAndMachineSetFileOnlyChanges(t *testing.T) {
	ios, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), ios)
	newMachine := func(id, path, content string) *fly.Machine {
		return &fly.Machine{ID: id, Config: &fly.MachineConfig{Files: []*fly.File{
			{GuestPath: "/shared", RawValue: new(base64.StdEncoding.EncodeToString([]byte(content)))},
			{GuestPath: path, SecretName: new("KEY")},
		}}}
	}
	ms := machine.NewMachineSet(nil, ios, "test", []*fly.Machine{
		newMachine("m1", "/new", "chosen"), newMachine("m2", "/new", "chosen"),
		newMachine("m3", "/old", "omitted"), newMachine("m4", "/new", "different"),
	}, false)

	saved, warnings, err := FromAppAndMachineSet(ctx, "test", ms)
	require.NoError(t, err)
	require.Equal(t, "chosen", saved.Files[0].RawValue)
	require.Equal(t, "KEY", saved.Files[1].SecretName)
	require.Contains(t, warnings, "Machine m3")
	require.Contains(t, warnings, "Machine m4")
	require.Equal(t, 2, strings.Count(warnings, `Change file "/shared"`))
	require.Contains(t, warnings, `Add file "/new"`)
	require.Contains(t, warnings, `Remove file "/old"`)
	for _, hidden := range []string{"chosen", "omitted", "different", "KEY"} {
		require.NotContains(t, warnings, hidden)
	}
}
