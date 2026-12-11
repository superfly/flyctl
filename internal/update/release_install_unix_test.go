//go:build !windows

package update

import (
	"archive/tar"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstallUnixReleaseFiles(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "flyctl")
	alias := filepath.Join(dir, "fly")
	require.NoError(t, os.WriteFile(target, []byte("old binary"), 0o755))
	require.NoError(t, os.Link(target, alias))

	require.NoError(t, installUnixReleaseFiles(target, []byte("new binary")))

	got, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, []byte("new binary"), got)
	info, err := os.Stat(target)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), info.Mode().Perm())
	got, err = os.ReadFile(alias)
	require.NoError(t, err)
	assert.Equal(t, []byte("new binary"), got)
	info, err = os.Lstat(alias)
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&os.ModeSymlink)
}

func TestInstallReleaseArchiveUsesFlyctlInstall(t *testing.T) {
	installDir := t.TempDir()
	t.Setenv("FLYCTL_INSTALL", installDir)
	archive := tarGzipArchive(t, &tar.Header{Name: "flyctl", Mode: 0o755, Size: 6, Typeflag: tar.TypeReg}, []byte("binary"))
	require.NoError(t, os.MkdirAll(filepath.Join(installDir, "bin"), 0o755))

	require.NoError(t, installReleaseArchive(archive, "flyctl_1.2.3_macOS_arm64.tar.gz"))
	got, err := os.ReadFile(filepath.Join(installDir, "bin", "flyctl"))
	require.NoError(t, err)
	assert.Equal(t, []byte("binary"), got)
}
