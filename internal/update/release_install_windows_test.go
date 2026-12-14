//go:build windows

package update

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/filemu"
)

func TestInstallWindowsReleaseFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bin")
	require.NoError(t, os.Mkdir(dir, 0o755))
	for _, name := range []string{"flyctl.exe", "fly.exe", "wintun.dll"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("old "+name), 0o600))
	}

	require.NoError(t, testWindowsInstall(t, t.Context(), dir, []byte("new binary"), []byte("new wintun")))
	for _, name := range []string{"flyctl.exe", "fly.exe"} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		assert.Equal(t, []byte("new binary"), got)
	}
	binary, err := os.Stat(filepath.Join(dir, "flyctl.exe"))
	require.NoError(t, err)
	alias, err := os.Stat(filepath.Join(dir, "fly.exe"))
	require.NoError(t, err)
	assert.True(t, os.SameFile(binary, alias))
	got, err := os.ReadFile(filepath.Join(dir, "wintun.dll"))
	require.NoError(t, err)
	assert.Equal(t, []byte("new wintun"), got)
	for _, name := range []string{"flyctl.exe", "fly.exe", "wintun.dll"} {
		assert.NoFileExists(t, filepath.Join(dir, name)+".old")
	}
}

func TestWindowsAliasFallsBackToCopy(t *testing.T) {
	stage := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(stage, "flyctl.exe"), []byte("verified"), 0o600))
	err := stageWindowsAlias(t.Context(), stage, func(string, string) error { return os.ErrPermission })
	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(stage, "fly.exe"))
	require.NoError(t, err)
	assert.Equal(t, "verified", string(got))
}

func TestInstallWindowsReleaseFilesCreatesDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bin")
	require.NoDirExists(t, dir)

	require.NoError(t, testWindowsInstall(t, t.Context(), dir, []byte("new binary"), []byte("new wintun")))
	assert.FileExists(t, filepath.Join(dir, "flyctl.exe"))
	assert.FileExists(t, filepath.Join(dir, "fly.exe"))
	assert.FileExists(t, filepath.Join(dir, "wintun.dll"))
}

func TestWindowsUpgradePreservesAnotherInstallersBackups(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bin")
	require.NoError(t, os.Mkdir(dir, 0o755))
	unlock, err := filemu.Lock(t.Context(), filepath.Join(dir, ".flyctl-update.lock"))
	require.NoError(t, err)
	defer unlock()

	// The first installer has moved its executables and is about to move the DLL.
	names := []string{"flyctl.exe.old", "fly.exe.old", "wintun.dll"}
	for _, name := range names {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	err = testWindowsInstall(t, ctx, dir, []byte("second"), []byte("second DLL"))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	checkWindowsOriginals(t, dir, names)
}

func TestWindowsUpgradeRollsBackAndReleasesLock(t *testing.T) {
	t.Run("normal", func(t *testing.T) { testWindowsUpgradeRollback(t, false) })
	t.Run("interrupted after first backup", func(t *testing.T) { testWindowsUpgradeRollback(t, true) })
}

func testWindowsUpgradeRollback(t *testing.T, interrupted bool) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "bin")
	require.NoError(t, os.Mkdir(dir, 0o755))
	names := []string{"flyctl.exe", "fly.exe", "wintun.dll"}
	for _, name := range names {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600))
	}

	if interrupted {
		exe := filepath.Join(dir, "flyctl.exe")
		require.NoError(t, os.Rename(exe, exe+".old"))
	}

	// An open handle without delete sharing blocks the DLL rename on Windows.
	dll, err := os.Open(filepath.Join(dir, "wintun.dll"))
	require.NoError(t, err)
	err = testWindowsInstall(t, t.Context(), dir, []byte("new"), []byte("new DLL"))
	require.NoError(t, dll.Close())
	var renameErr *os.LinkError
	require.ErrorAs(t, err, &renameErr)
	// Resolving the install directory can change the case of the path.
	held, err := os.Stat(dll.Name())
	require.NoError(t, err)
	blocked, err := os.Stat(renameErr.Old)
	require.NoError(t, err)
	require.True(t, os.SameFile(held, blocked))
	checkWindowsOriginals(t, dir, names)
	require.NoError(t, testWindowsInstall(t, t.Context(), dir, []byte("new"), []byte("new DLL")))
}

func checkWindowsOriginals(t *testing.T, dir string, names []string) {
	t.Helper()
	for _, name := range names {
		got, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		assert.Equal(t, name, string(got))
	}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, len(names)+1) // the originals and the lock file
}

func testWindowsInstall(t *testing.T, ctx context.Context, dir string, binary, dll []byte) error {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range map[string][]byte{"flyctl.exe": binary, "wintun.dll": dll} {
		w, err := zw.Create(name)
		require.NoError(t, err)
		_, err = w.Write(data)
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())

	return installTestArchive(t, ctx, dir, buf.Bytes(), &buf)
}
