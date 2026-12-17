package deploy

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appconfig"
)

func TestManifest(t *testing.T) {
	m := NewManifest("app1", nil, MachineDeploymentArgs{})
	var buf bytes.Buffer
	m.Encode(&buf)
	assert.Contains(t, buf.String(), "{")
}

func TestManifestKeepsSkipFlagsApart(t *testing.T) {
	type skips struct{ smoke, health, dns, releaseCommand bool }
	skipsOf := func(args MachineDeploymentArgs) skips {
		return skips{args.SkipSmokeChecks, args.SkipHealthChecks, args.SkipDNSChecks, args.SkipReleaseCommand}
	}
	for _, args := range []MachineDeploymentArgs{
		{SkipSmokeChecks: true},
		{SkipHealthChecks: true},
		{SkipDNSChecks: true},
		{SkipReleaseCommand: true},
	} {
		var buf bytes.Buffer
		require.NoError(t, NewManifest("app1", nil, args).Encode(&buf))
		saved, err := manifestFromReader(&buf)
		require.NoError(t, err)
		// A deploy resumed with --from-manifest must skip exactly what the original deploy skipped.
		assert.Equal(t, skipsOf(args), skipsOf(argsFromManifest(saved, nil)))
	}
}

func TestManifestStoredRelease(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("settings", []byte("unrelated"), 0o600))
	cfg, err := appconfig.FromDefinition(&fly.Definition{
		"app":   "sample",
		"files": []any{map[string]any{"guest_path": "/config", "local_path": "settings"}},
	})
	require.NoError(t, err)
	override := &fly.File{GuestPath: "/config", RawValue: new("b2s=")}
	for _, files := range [][]*fly.File{nil, {override}} {
		var buf bytes.Buffer
		require.NoError(t, NewManifest("sample", cfg, MachineDeploymentArgs{Files: files}).Encode(&buf))
		saved, err := manifestFromReader(&buf)
		require.NoError(t, err)
		ctx := appconfig.WithConfig(t.Context(), saved.Config)
		got, err := determineAppConfigForMachines(ctx, argsFromManifest(saved, nil))
		if files == nil {
			require.ErrorContains(t, err, "stored release")

			continue
		}
		require.NoError(t, err)
		m, err := got.ToMachineConfig("app", nil)
		require.NoError(t, err)
		require.Equal(t, files, m.Files)
	}
}

func TestManifestComposePath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.Mkdir("api", 0o700))
	compose := []byte("services:\n  web:\n    image: example\n    volumes: ['./settings:/config']\n")
	require.NoError(t, os.WriteFile("compose.yaml", compose, 0o600))
	require.NoError(t, os.WriteFile("settings", []byte("root"), 0o600))
	require.NoError(t, os.WriteFile("api/compose.yaml", compose, 0o600))
	require.NoError(t, os.WriteFile("api/settings", []byte("api"), 0o600))
	for _, file := range []string{"api/compose.yaml", "compose.yaml", ""} {
		t.Run("file="+file, func(t *testing.T) {
			path := filepath.Join(dir, "api", "fly.toml")
			require.NoError(t, os.WriteFile(path, []byte("app='sample'\n[build.compose]\nfile='"+file+"'\n"), 0o600))
			cfg, err := appconfig.LoadConfig(path)
			require.NoError(t, err)
			var buf bytes.Buffer
			require.NoError(t, NewManifest("sample", cfg, MachineDeploymentArgs{}).Encode(&buf))
			require.NotContains(t, buf.String(), dir)
			require.Equal(t, file, cfg.Build.Compose.File)
			saved, err := manifestFromReader(&buf)
			require.NoError(t, err)
			require.Equal(t, file, saved.Config.Build.Compose.File)
			if file == "" {
				require.Equal(t, "compose.yaml", filepath.ToSlash(saved.DetectedComposeFile))
			} else {
				require.Empty(t, saved.DetectedComposeFile)
			}
			want := "cm9vdA=="
			if file == "api/compose.yaml" {
				want = "YXBp"
			}
			for _, c := range []*appconfig.Config{cfg, saved.Config} {
				md, err := stabMachineDeployment(c)
				require.NoError(t, err)
				input, err := md.launchInputForLaunch("app", nil)
				require.NoError(t, err)
				require.Len(t, input.Config.Containers, 1)
				require.Len(t, input.Config.Containers[0].Files, 1)
				require.Equal(t, want, *input.Config.Containers[0].Files[0].RawValue)
			}
			// Removing the selected file must not silently switch to the other one on resume.
			selected := file
			if selected == "" {
				selected = "compose.yaml"
			}
			require.NoError(t, os.Rename(selected, "moved.yaml"))
			t.Cleanup(func() { require.NoError(t, os.Rename("moved.yaml", selected)) })
			_, err = saved.Config.ToMachineConfig("app", nil)
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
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
