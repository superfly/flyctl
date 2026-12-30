package appconfig

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/flyerr"
)

func TestMachineFilesMonorepo(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.Mkdir(filepath.Join(dir, "nested"), 0o755))
	write := func(name, data string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600))
	}
	write("settings", "project")
	write("nested/settings", "nested")
	const machine = `{"containers":[{"name":"app","files":[{"guest_path":"/config","local_path":"./settings"}]}]}`
	write("nested/machine.json", machine)
	write("nested/shared.yaml", "services:\n  app:\n    image: example\n    volumes: ['../settings:/config:ro']\n")
	write("nested/parent.yaml", "services:\n  app:\n    image: example\n    volumes: ['..:/workspace', '../:/src', './../settings:/config:ro']\n")
	write("nested/compose.yaml", "services:\n  app:\n    image: example\n    volumes: ['./settings:/config:ro', 'data:/data']\nvolumes:\n  data: {}\n")
	for _, tc := range []struct{ name, config, want string }{
		{"inline", "machine_config = '" + machine + "'", "project"},
		{"json", "machine_config = 'nested/machine.json'", "project"},
		{"compose", "[build.compose]\nfile = 'nested/compose.yaml'", "nested"},
		{"shared compose mount", "[build.compose]\nfile = 'nested/shared.yaml'", "project"},
		{"absolute compose with shared mount", "[build.compose]\nfile = '" + filepath.Join(dir, "nested", "shared.yaml") + "'", "project"},
		{"parent directory mounts", "[build.compose]\nfile = 'nested/parent.yaml'", "project"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write("nested/fly.toml", "app = 'sample'\n"+tc.config+"\n[[files]]\nguest_path = '/top'\nlocal_path = 'settings'\n")
			cfg, err := LoadConfig(filepath.Join(dir, "nested", "fly.toml"))
			require.NoError(t, err)
			require.NoError(t, cfg.MergeFiles(nil))
			m, err := cfg.ToMachineConfig("app", nil)
			require.NoError(t, err)
			require.Len(t, m.Files, 1)
			require.Equal(t, base64.StdEncoding.EncodeToString([]byte("project")), *m.Files[0].RawValue)
			require.Len(t, m.Containers, 1)
			require.Len(t, m.Containers[0].Files, 1)
			require.Equal(t, base64.StdEncoding.EncodeToString([]byte(tc.want)), *m.Containers[0].Files[0].RawValue)
		})
	}
}

func TestMachineFilesRejectExternalSources(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "project")
	require.NoError(t, os.Mkdir(dir, 0o700))
	t.Chdir(dir)
	require.NoError(t, os.WriteFile("../other.json", []byte("{}"), 0o600))
	require.NoError(t, os.WriteFile("../other.yaml", []byte("services:\n  web:\n    image: example\n"), 0o600))
	target := filepath.Join(parent, "other")
	require.NoError(t, os.WriteFile(target, []byte("fixture"), 0o600))
	cfg := NewConfig()
	cfg.SetConfigFilePath(filepath.Join(dir, "fly.toml"))
	cfg.Files = []File{{GuestPath: "/config", LocalPath: target}}
	err := cfg.MergeFiles(nil)
	require.ErrorContains(t, err, "must be inside the project")
	require.True(t, flyerr.IsExpected(err))

	cfg.Files[0].LocalPath = "../other"
	err = cfg.MergeFiles(nil)
	require.ErrorContains(t, err, "must be inside the project")
	require.True(t, flyerr.IsExpected(err))

	cfg.Files[0].LocalPath = "missing"
	err = cfg.MergeFiles(nil)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.False(t, flyerr.IsExpected(err))

	for _, conf := range []string{
		`machine_config = '{"files":[{"guest_path":"/config","local_path":"../other"}]}'`,
		`machine_config = '{"containers":[{"name":"app","files":[{"guest_path":"/config","local_path":"../other"}]}]}'`,
		`machine_config = '../other.json'`,
		"[build.compose]\nfile = '../other.yaml'",
	} {
		path := filepath.Join(dir, "fly.toml")
		require.NoError(t, os.WriteFile(path, []byte("app = 'sample'\n"+conf), 0o600))
		cfg, err := LoadConfig(path)
		require.NoError(t, err)
		_, err = cfg.ToMachineConfig("app", nil)
		require.ErrorContains(t, err, "project", conf)
	}
}

func TestStoredReleaseSources(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("machine.json", []byte("{}"), 0o600))
	require.NoError(t, os.WriteFile("compose.yaml", []byte("services:\n  web:\n    image: example\n"), 0o600))
	require.NoError(t, os.WriteFile("settings", []byte("unrelated"), 0o600))
	for _, data := range []fly.Definition{
		{"machine_config": "machine.json"},
		{"experimental": map[string]any{"machine_config": "machine.json"}},
		{"build": map[string]any{"compose": map[string]any{"file": "compose.yaml"}}},
		{"machine_config": `{"files":[{"guest_path":"/cfg","local_path":"settings"}]}`},
	} {
		cfg, err := FromDefinition(&data)
		require.NoError(t, err)
		cfg.SetWorkingDirectory(".")
		_, err = cfg.PreviewMachineConfig(t.Context(), "app")
		require.ErrorContains(t, err, "stored release", data)
		err, details := cfg.WithoutLocalSources().Validate(t.Context())
		require.NoError(t, err, details)
		_, err = cfg.ToMachineConfig("app", nil)
		require.ErrorContains(t, err, "stored release", data)
	}
	cfg, err := cfgFromJSON(`{"files":[{"guest_path":"/a","raw_value":"ok"},{"guest_path":"/b","secret_name":"B"}]}`)
	require.NoError(t, err)
	m, err := cfg.ToMachineConfig("app", nil)
	require.NoError(t, err)
	require.Equal(t, []*fly.File{{GuestPath: "/a", RawValue: new("b2s=")}, {GuestPath: "/b", SecretName: new("B")}}, m.Files)
}
