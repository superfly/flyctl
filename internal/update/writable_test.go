package update

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWritableDir(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, writableDir(dir))

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries, "the check leaves nothing behind")

	err = writableDir(filepath.Join(dir, "missing"))
	require.ErrorContains(t, err, "can't write to")

	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permissions don't stop this user writing here")
	}

	readOnly := filepath.Join(dir, "ro")
	require.NoError(t, os.Mkdir(readOnly, 0o555))
	t.Cleanup(func() { os.Chmod(readOnly, 0o755) })

	err = writableDir(readOnly)
	require.ErrorContains(t, err, "this process can't write to "+readOnly+", where upgrading replaces flyctl")
	require.ErrorIs(t, err, os.ErrPermission)
}
