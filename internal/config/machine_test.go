package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
)

func TestMachineJSONFileSources(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "machine.json")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "data"), []byte("abc"), 0o600))
	require.NoError(t, os.WriteFile(path, []byte(`{"files":[
		{"guest_path":"/local","local_path":"data"},
		{"guest_path":"/literal","raw_value":"YWJj"},
		{"guest_path":"/secret","secret_name":"EXAMPLE"}
	]}`), 0o600))
	var m fly.MachineConfig
	require.NoError(t, ParseConfig(&m, path))
	require.Len(t, m.Files, 3)
	require.Equal(t, "YWJj", *m.Files[0].RawValue)
	require.Equal(t, "YWJj", *m.Files[1].RawValue)
	require.Equal(t, "EXAMPLE", *m.Files[2].SecretName)
	require.Error(t, ParseProjectConfig(&m, dir, path))
}
