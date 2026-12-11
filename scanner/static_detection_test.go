package scanner

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRailsDetectionDoesNotExecuteProjectCode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses executable shell fixtures")
	}

	projectDir := t.TempDir()
	binDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "executed")

	writeExecutable(t, filepath.Join(binDir, "ruby"), "#!/bin/sh\ncase \"$1\" in *bin/rails) : > \"$MARKER\"; printf '/up\\n';; esac\n")
	writeExecutable(t, filepath.Join(binDir, "bundle"), "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", binDir)
	t.Setenv("MARKER", marker)
	t.Chdir(projectDir)

	require.NoError(t, os.MkdirAll(filepath.Join(projectDir, "bin"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(projectDir, "config"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "bin", "rails"), []byte("raise 'executed'\n"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "Gemfile"), []byte("gem 'rails'\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "config", "master.key"), []byte("test-key\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "config", "routes.rb"), []byte("get \"up\" => \"rails/health#show\", as: :rails_health_check\n"), 0o600))

	info, err := configureRails(projectDir, &ScannerConfig{})
	require.NoError(t, err)
	require.NotNil(t, info)
	require.NoFileExists(t, marker)
	require.NoError(t, info.PreLaunchCallback())
	require.FileExists(t, marker)
	require.Equal(t, "/up", info.HttpCheckPath)
	require.Equal(t, map[string]string{"X-Forwarded-Proto": "https"}, info.HttpCheckHeaders)
}

func TestPhoenixDetectionDoesNotExecuteProjectCode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses executable shell fixtures")
	}

	projectDir := t.TempDir()
	binDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "executed")

	writeExecutable(t, filepath.Join(binDir, "mix"), "#!/bin/sh\n: > \"$MARKER\"\n")
	t.Setenv("PATH", binDir)
	t.Setenv("MARKER", marker)
	t.Chdir(projectDir)

	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "mix.exs"), []byte("{:phoenix, \"~> 1.7.9\"}\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "mix.lock"), []byte("%{\"phoenix\": {:hex, :phoenix, \"1.7.18\"}}\n"), 0o600))

	info, err := configurePhoenix(projectDir, &ScannerConfig{})
	require.NoError(t, err)
	require.NotNil(t, info)
	require.False(t, info.SkipDeploy)
	require.NoFileExists(t, marker)
}

func TestPhoenixReleaseGeneratorSupport(t *testing.T) {
	for _, test := range []struct {
		name      string
		file      string
		contents  string
		known     bool
		supported bool
	}{
		{name: "current lock", file: "mix.lock", contents: `%{"phoenix": {:hex, :phoenix, "1.7.18"}}`, known: true, supported: true},
		{name: "before generator", file: "mix.lock", contents: `%{"phoenix": {:hex, :phoenix, "1.6.2"}}`, known: true, supported: false},
		{name: "first generator", file: "mix.lock", contents: `%{"phoenix": {:hex, :phoenix, "1.6.3"}}`, known: true, supported: true},
		{name: "supported 1.6 lock", file: "mix.lock", contents: `%{"phoenix": {:hex, :phoenix, "1.6.16"}}`, known: true, supported: true},
		{name: "prerelease", file: "mix.lock", contents: `%{"phoenix": {:hex, :phoenix, "1.8.0-rc.3"}, "phoenix_live_view": {:hex, :phoenix_live_view, "1.0.0", ["phoenix (~> 1.7.7 or ~> 1.8.0)"]}}`, known: true, supported: true},
		{name: "minor constraint", file: "mix.exs", contents: `{:phoenix, "~> 1.7"}`, known: true, supported: true},
		{name: "patch constraint", file: "mix.exs", contents: `{:phoenix, "~> 1.7.2"}`, known: true, supported: true},
		{name: "unrelated dependency", file: "mix.exs", contents: `{:phoenix_live_view, "~> 1.0"}`, known: false, supported: false},
		{name: "unknown", file: "mix.exs", contents: `{:phoenix, path: "../phoenix"}`, known: false, supported: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, test.file), []byte(test.contents), 0o600))

			known, supported := phoenixReleaseGeneratorSupport(dir)
			require.Equal(t, test.known, known)
			require.Equal(t, test.supported, supported)
		})
	}
}

func TestPhoenixUnsupportedVersionSkipsReleaseGenerator(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "mix.exs"), []byte(`{:phoenix, "~> 1.6.2"}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "mix.lock"), []byte(`%{"phoenix": {:hex, :phoenix, "1.6.2"}}`), 0o600))

	info, err := configurePhoenix(dir, &ScannerConfig{})
	require.NoError(t, err)
	require.NotNil(t, info)
	require.True(t, info.SkipDeploy)
	require.Len(t, info.PreLaunchCommands, 2)
	for _, command := range info.PreLaunchCommands {
		require.NotEqual(t, []string{"phx.gen.release", "--docker"}, command.Args)
	}
}

func writeExecutable(t *testing.T, path, contents string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o700))
}
