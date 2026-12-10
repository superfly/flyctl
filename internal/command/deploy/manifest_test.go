package deploy

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestManifest(t *testing.T) {
	m := NewManifest("app1", nil, MachineDeploymentArgs{})
	var buf bytes.Buffer
	m.Encode(&buf)
	assert.Contains(t, buf.String(), "{")
}

func TestManifestWriteToFileProtectsSensitiveContents(t *testing.T) {
	m := NewManifest("app1", nil, MachineDeploymentArgs{EnvFromFlags: []string{"TOKEN=secret"}})

	t.Run("replaces permissive file with owner-only file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "manifest.json")
		require.NoError(t, os.WriteFile(path, []byte("old\n"), 0o644))

		require.NoError(t, m.WriteToFile(path))
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Contains(t, string(data), "TOKEN=secret")

		if runtime.GOOS != "windows" {
			info, err := os.Stat(path)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		}
	})

	t.Run("does not follow final symlink", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation requires additional privileges on Windows")
		}

		dir := t.TempDir()
		target := filepath.Join(dir, "target")
		path := filepath.Join(dir, "manifest.json")
		require.NoError(t, os.WriteFile(target, []byte("keep\n"), 0o600))
		require.NoError(t, os.Symlink(target, path))

		require.NoError(t, m.WriteToFile(path))
		data, err := os.ReadFile(target)
		require.NoError(t, err)
		assert.Equal(t, "keep\n", string(data))
		info, err := os.Lstat(path)
		require.NoError(t, err)
		assert.Zero(t, info.Mode()&os.ModeSymlink)
	})
}
