package projectfile

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReadProjectFile(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "dir"), 0o700))
	file := filepath.Join(root, "dir", "file")
	require.NoError(t, os.WriteFile(file, []byte("ok"), 0o600))
	got, err := Read(root, "dir", "./file")
	require.NoError(t, err)
	require.Equal(t, "ok", string(got))
	got, err = Read(root, "dir", "../dir/file")
	require.NoError(t, err)
	require.Equal(t, "ok", string(got))
	_, err = Read(root, "dir", "../../outside")
	require.ErrorContains(t, err, "inside the project")
	for _, name := range []string{".", "./", "..", "../", "./../", "../."} {
		_, err := Read(root, "dir", name)
		require.ErrorIs(t, err, ErrDirectory, name)
	}
	for _, name := range []string{"../..", "../../", "./../../file", "../dir/../file"} {
		_, err := Read(root, "dir", name)
		require.ErrorContains(t, err, "inside the project", name)
	}

	for _, name := range []string{file, ".", "dir", "dir/../dir/file", "../file"} {
		_, err := Read(root, ".", name)
		require.Error(t, err, name)
	}
	require.NoError(t, os.Truncate(file, maxSize))
	got, err = Read(root, ".", "dir/file")
	require.NoError(t, err)
	require.Len(t, got, maxSize)
	require.NoError(t, os.Truncate(file, maxSize+1))
	got, err = Read(root, ".", "dir/file")
	require.ErrorContains(t, err, "1 MiB")
	require.Nil(t, got)
}

func TestReadProjectFileRejectsLinks(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "dir"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "dir", "file"), []byte("ok"), 0o600))
	if err := os.Symlink("dir", filepath.Join(root, "alias")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	require.NoError(t, os.Symlink(filepath.Join("dir", "file"), filepath.Join(root, "link")))
	for _, name := range []string{"alias/file", "link"} {
		_, err := Read(root, ".", name)
		require.ErrorContains(t, err, "symbolic link")
	}
	_, err := Read(root, "dir", "../alias/file")
	require.ErrorContains(t, err, "symbolic link")
}
