//go:build windows

package update

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstallWindowsReleaseFiles(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"flyctl.exe", "fly.exe", "wintun.dll"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("old "+name), 0o600))
	}

	require.NoError(t, installWindowsReleaseFiles(dir, []byte("new binary"), []byte("new wintun")))
	for _, name := range []string{"flyctl.exe", "fly.exe"} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		assert.Equal(t, []byte("new binary"), got)
	}
	got, err := os.ReadFile(filepath.Join(dir, "wintun.dll"))
	require.NoError(t, err)
	assert.Equal(t, []byte("new wintun"), got)
	for _, name := range []string{"flyctl.exe", "fly.exe", "wintun.dll"} {
		assert.NoFileExists(t, filepath.Join(dir, name)+".old")
	}
}

func TestInstallWindowsReleaseFilesCreatesDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bin")
	require.NoDirExists(t, dir)

	require.NoError(t, installWindowsReleaseFiles(dir, []byte("new binary"), []byte("new wintun")))
	assert.FileExists(t, filepath.Join(dir, "flyctl.exe"))
	assert.FileExists(t, filepath.Join(dir, "fly.exe"))
	assert.FileExists(t, filepath.Join(dir, "wintun.dll"))
}
