//go:build !windows

package update

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstallUnixReleaseFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bin")
	require.NoError(t, os.Mkdir(dir, 0o755))
	target := filepath.Join(dir, "flyctl")
	alias := filepath.Join(dir, "fly")
	require.NoError(t, os.WriteFile(target, []byte("old binary"), 0o755))
	require.NoError(t, os.Link(target, alias))

	archive := tarGzipArchive(t, &tar.Header{Name: "flyctl", Size: 10, Typeflag: tar.TypeReg}, []byte("new binary"))
	require.NoError(t, installTestArchive(t, t.Context(), dir, archive, bytes.NewReader(archive)))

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
	dir := filepath.Join(installDir, "bin")
	archive := tarGzipArchive(t, &tar.Header{Name: "flyctl", Mode: 0o755, Size: 6, Typeflag: tar.TypeReg}, []byte("binary"))

	require.NoError(t, installTestArchive(t, t.Context(), dir, archive, bytes.NewReader(archive)))
	got, err := os.ReadFile(filepath.Join(installDir, "bin", "flyctl"))
	require.NoError(t, err)
	assert.Equal(t, []byte("binary"), got)
}
