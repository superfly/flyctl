package appconfig

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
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
		{"compose", "[build.compose]\nfile = 'compose.yaml'", "nested"},
		{"shared compose mount", "[build.compose]\nfile = 'shared.yaml'", "project"},
		{"parent directory mounts", "[build.compose]\nfile = 'parent.yaml'", "project"},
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
	dir := t.TempDir()
	t.Chdir(dir)
	target := filepath.Join(t.TempDir(), "other")
	require.NoError(t, os.WriteFile(target, []byte("fixture"), 0o600))
	cfg := NewConfig()
	cfg.SetConfigFilePath(filepath.Join(dir, "fly.toml"))
	cfg.Files = []File{{GuestPath: "/config", LocalPath: target}}
	require.Error(t, cfg.MergeFiles(nil))

	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services:\n  app:\n    image: example\n    volumes: ['../other:/config']\n"), 0o600))
	for _, conf := range []string{
		`machine_config = '{"files":[{"guest_path":"/config","local_path":"../other"}]}'`,
		`machine_config = '{"containers":[{"name":"app","files":[{"guest_path":"/config","local_path":"../other"}]}]}'`,
		`machine_config = '../other.json'`,
		"[build.compose]\nfile = '../other.yaml'",
		"[build.compose]\nfile = 'compose.yaml'",
	} {
		path := filepath.Join(dir, "fly.toml")
		require.NoError(t, os.WriteFile(path, []byte("app = 'sample'\n"+conf), 0o600))
		cfg, err := LoadConfig(path)
		require.NoError(t, err)
		_, err = cfg.ToMachineConfig("app", nil)
		require.ErrorContains(t, err, "project", conf)
	}
}
