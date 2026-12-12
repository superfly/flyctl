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
		require.ErrorIs(t, err, errDirectory, name)
	}
	for _, name := range []string{"../..", "../../", "./../../file"} {
		_, err := Read(root, "dir", name)
		require.ErrorContains(t, err, "inside the project", name)
	}

	for _, name := range []string{file, "dir/../dir/file"} {
		got, err := Read(root, ".", name)
		require.NoError(t, err)
		require.Equal(t, "ok", string(got))
	}
	for _, name := range []string{".", "dir", "../file"} {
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

func TestReadProjectFileLinks(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "project")
	require.NoError(t, os.Mkdir(root, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(parent, "other"), []byte("other"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(root, "dir"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "dir", "file"), []byte("ok"), 0o600))
	if err := os.Symlink("dir", filepath.Join(root, "alias")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	require.NoError(t, os.Symlink(filepath.Join("dir", "file"), filepath.Join(root, "link")))
	for _, name := range []string{"alias/file", "link"} {
		got, err := Read(root, ".", name)
		require.NoError(t, err)
		require.Equal(t, "ok", string(got))
	}
	require.NoError(t, os.Symlink("../other", filepath.Join(root, "outside")))
	require.NoError(t, os.Symlink("..", filepath.Join(root, "parent")))
	for _, name := range []string{"outside", "parent/other"} {
		got, err := Read(root, ".", name)
		require.Error(t, err)
		require.Nil(t, got)
	}
}
