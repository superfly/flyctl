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
	require.NoError(t, os.Truncate(file, maxFileSize))
	got, err = Read(root, ".", "dir/file")
	require.NoError(t, err)
	require.Len(t, got, maxFileSize)
	require.NoError(t, os.Truncate(file, maxFileSize+1))
	got, err = Read(root, ".", "dir/file")
	require.ErrorContains(t, err, "1 MiB")
	require.Nil(t, got)
}

func TestReadProjectFileConfigLimit(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "machine.json")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	require.NoError(t, os.Truncate(path, maxConfigSize))
	data, err := ReadConfig(root, "machine.json")
	require.NoError(t, err)
	require.Len(t, data, maxConfigSize)

	require.NoError(t, os.Truncate(path, maxConfigSize+1))
	data, err = ReadConfig(root, "machine.json")
	require.ErrorContains(t, err, "exceeds 16 MiB")
	require.Nil(t, data)
	data, err = ReadExplicitConfig(path)
	require.ErrorContains(t, err, "exceeds 16 MiB")
	require.Nil(t, data)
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
	require.NoError(t, os.Symlink(filepath.Join(root, "dir"), filepath.Join(root, "absdir")))
	require.NoError(t, os.Symlink(filepath.Join(root, "dir", "file"), filepath.Join(root, "absfile")))
	require.NoError(t, os.Symlink("absdir", filepath.Join(root, "chain")))
	for _, name := range []string{"alias/file", "link", "absfile", "absdir/file", "chain/file"} {
		got, err := Read(root, ".", name)
		require.NoError(t, err)
		require.Equal(t, "ok", string(got))
	}
	require.NoError(t, os.Symlink("../other", filepath.Join(root, "outside")))
	require.NoError(t, os.Symlink("..", filepath.Join(root, "parent")))
	require.NoError(t, os.Symlink(filepath.Join(parent, "other"), filepath.Join(root, "external")))
	require.NoError(t, os.Symlink(filepath.Join(root, "outside"), filepath.Join(root, "indirect")))
	require.NoError(t, os.Symlink(filepath.Join(root, "loop"), filepath.Join(root, "loop")))
	for _, name := range []string{"outside", "parent/other", "external", "indirect", "loop"} {
		got, err := Read(root, ".", name)
		require.Error(t, err)
		require.Nil(t, got)
	}
}
