package projectfile

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReadProjectFile(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "dir"), 0o700))
	file := filepath.Join(root, "dir", "file")
	require.NoError(t, os.WriteFile(file, []byte("ok"), 0o600))
	got, err := At(root).Read("dir", "./file")
	require.NoError(t, err)
	require.Equal(t, "ok", string(got))
	got, err = At(root).Read("dir", "../dir/file")
	require.NoError(t, err)
	require.Equal(t, "ok", string(got))
	_, err = At(root).Read("dir", "missing")
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NotContains(t, err.Error(), "must resolve inside")
	_, err = At(root).Read("dir", "../../outside")
	require.ErrorContains(t, err, "inside the project")
	for _, name := range []string{".", "./", "..", "../", "./../", "../."} {
		_, err := At(root).Read("dir", name)
		require.ErrorIs(t, err, errDirectory, name)
	}
	for _, name := range []string{"../..", "../../", "./../../file"} {
		_, err := At(root).Read("dir", name)
		require.ErrorContains(t, err, "inside the project", name)
	}

	for _, name := range []string{file, "dir/../dir/file"} {
		got, err := At(root).Read(".", name)
		require.NoError(t, err)
		require.Equal(t, "ok", string(got))
	}
	for _, name := range []string{".", "dir", "../file"} {
		_, err := At(root).Read(".", name)
		require.Error(t, err, name)
	}
	require.NoError(t, os.Truncate(file, maxFileSize))
	got, err = At(root).Read(".", "dir/file")
	require.NoError(t, err)
	require.Len(t, got, maxFileSize)
	require.NoError(t, os.Truncate(file, maxFileSize+1))
	got, err = At(root).Read(".", "dir/file")
	require.ErrorContains(t, err, "1 MiB")
	require.Nil(t, got)
}

func TestReadProjectFileConfigLimit(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "machine.json")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	require.NoError(t, os.Truncate(path, maxConfigSize))
	data, err := At(root).ReadConfig("machine.json")
	require.NoError(t, err)
	require.Len(t, data, maxConfigSize)

	require.NoError(t, os.Truncate(path, maxConfigSize+1))
	data, err = At(root).ReadConfig("machine.json")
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
	require.NoError(t, os.Symlink(root, filepath.Join(root, "self")))
	for _, name := range []string{"alias/file", "link", "absfile", "absdir/file", "chain/file", "self/dir/file"} {
		got, err := At(root).Read(".", name)
		require.NoError(t, err)
		require.Equal(t, "ok", string(got))
	}
	if runtime.GOOS != "windows" {
		// Unix follows the link before interpreting parent segments.
		require.NoError(t, os.Mkdir(filepath.Join(root, "dir", "deep"), 0o700))
		require.NoError(t, os.Symlink("dir/deep", filepath.Join(root, "current")))
		got, err := At(root).Read(".", "current/../../dir/file")
		require.NoError(t, err)
		require.Equal(t, "ok", string(got))
	}
	require.NoError(t, os.Symlink("../other", filepath.Join(root, "outside")))
	require.NoError(t, os.Symlink("..", filepath.Join(root, "parent")))
	require.NoError(t, os.Symlink(filepath.Join(parent, "other"), filepath.Join(root, "external")))
	require.NoError(t, os.Symlink(filepath.Join(root, "outside"), filepath.Join(root, "indirect")))
	require.NoError(t, os.Symlink(filepath.Join(root, "loop"), filepath.Join(root, "loop")))
	for _, name := range []string{"outside", "parent/other", "external", "indirect", "loop"} {
		got, err := At(root).Read(".", name)
		require.Error(t, err)
		require.Nil(t, got)
	}
}

func TestFindConfigLinks(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.Mkdir("api", 0o700))
	if err := os.Symlink("missing.yaml", "api/compose.yaml"); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	require.NoError(t, os.WriteFile("service.yml", []byte("service"), 0o600))
	require.NoError(t, os.Symlink(filepath.Join(dir, "service.yml"), "api/compose.yml"))
	project := At(dir)
	find := func() (string, error) {
		return project.FindConfig("api/fly.toml", []string{"compose.yaml", "compose.yml"})
	}

	path, err := find()
	require.NoError(t, err)
	require.Equal(t, "api/compose.yml", filepath.ToSlash(path))
	data, err := project.ReadConfig(path)
	require.NoError(t, err)
	require.Equal(t, "service", string(data))

	// The deploy root wins even if the config directory has a valid file.
	require.NoError(t, os.WriteFile("compose.yaml", []byte("root"), 0o600))
	path, err = find()
	require.NoError(t, err)
	require.Equal(t, "compose.yaml", path)
	require.NoError(t, os.Rename("compose.yaml", "root.yml"))
	require.NoError(t, os.Symlink("missing-root.yml", "compose.yaml"))
	path, err = find()
	require.NoError(t, err)
	require.Equal(t, "api/compose.yml", filepath.ToSlash(path))

	require.NoError(t, os.Rename("service.yml", "moved.yml"))
	path, err = find()
	require.NoError(t, err)
	require.Empty(t, path)

	// A loop is a configuration error, even with a valid fallback.
	require.NoError(t, os.Rename("moved.yml", "service.yml"))
	require.NoError(t, os.Symlink("compose.yaml", "api/missing.yaml"))
	_, err = find()
	require.ErrorContains(t, err, "too many symbolic links")
}

func TestFindConfigWithExternalAppConfig(t *testing.T) {
	dir := t.TempDir()
	project := filepath.Join(dir, "service")
	require.NoError(t, os.Mkdir(project, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fly.toml"), []byte("[build.compose]"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("external"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(project, "compose.yml"), []byte("local"), 0o600))

	root := At(project)
	names := []string{"compose.yaml", "compose.yml"}
	for _, config := range []string{"../fly.toml", filepath.Join(dir, "fly.toml")} {
		path, err := root.FindConfig(config, names)
		require.NoError(t, err)
		require.Equal(t, "compose.yml", path)
	}

	t.Run("linked config directory", func(t *testing.T) {
		if err := os.Symlink("..", filepath.Join(project, "relative")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		require.NoError(t, os.Symlink(dir, filepath.Join(project, "absolute")))
		for _, config := range []string{"relative/fly.toml", "absolute/fly.toml"} {
			path, err := root.FindConfig(config, names)
			require.NoError(t, err)
			require.Equal(t, "compose.yml", path)
		}
	})

	// An external --config never makes external Compose files eligible.
	require.NoError(t, os.Rename(filepath.Join(project, "compose.yml"), filepath.Join(project, "moved.yml")))
	path, err := root.FindConfig("../fly.toml", names)
	require.NoError(t, err)
	require.Empty(t, path)
	_, err = root.ReadConfig("../compose.yaml")
	require.ErrorIs(t, err, errOutsideProject)
	require.EqualError(t, err, `project file "../compose.yaml" must be inside the project`)
}
