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

	writeExecutable(t, filepath.Join(binDir, "ruby"), "#!/bin/sh\ncase \"$1\" in *bin/rails) : > \"$MARKER\";; esac\n")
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
		contents  string
		known     bool
		supported bool
	}{
		{name: "current lock", contents: `%{"phoenix": {:hex, :phoenix, "1.7.18"}}`, known: true, supported: true},
		{name: "old lock", contents: `%{"phoenix": {:hex, :phoenix, "1.6.16"}}`, known: true, supported: false},
		{name: "constraint", contents: `{:phoenix, "~> 1.7.9"}`, known: true, supported: true},
		{name: "unknown", contents: `{:phoenix, path: "../phoenix"}`, known: false, supported: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "mix.exs"), []byte(test.contents), 0o600))

			known, supported := phoenixReleaseGeneratorSupport(dir)
			require.Equal(t, test.known, known)
			require.Equal(t, test.supported, supported)
		})
	}
}

func writeExecutable(t *testing.T, path, contents string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o700))
}
