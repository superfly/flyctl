//go:build !windows

package update

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLiveVerifiedReleaseInstall(t *testing.T) {
	if os.Getenv("FLYCTL_LIVE_RELEASE_TEST") == "" {
		t.Skip("set FLYCTL_LIVE_RELEASE_TEST to run")
	}
	release, err := LatestRelease(t.Context(), "stable")
	require.NoError(t, err)
	archive, name, err := downloadVerifiedRelease(t.Context(), release)
	require.NoError(t, err)
	binary, err := extractTarGzipFile(archive, "flyctl")
	require.NoError(t, err)

	installDir := t.TempDir()
	t.Setenv("FLYCTL_INSTALL", installDir)
	target := filepath.Join(installDir, "bin", "flyctl")
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
	require.NoError(t, installUnixReleaseFiles(target, binary))
	cmd := exec.Command(target, "version")
	cmd.Env = append(os.Environ(), "FLY_CONFIG_DIR="+t.TempDir())
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	assert.Contains(t, string(out), release.Version)
	assert.NotEmpty(t, name)
}
