package launch

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLaunchConfigJunction(t *testing.T) {
	root := t.TempDir()
	if strings.HasPrefix(root, `\\`) {
		t.Skip("cmd.exe cannot create junctions from a UNC working directory")
	}
	dir := filepath.Join(root, "app")
	writeFiles(t, root, map[string]string{"app/conf/dev.toml": "app = 'old'\n", "other/dev.toml": "app = 'other'\n"})

	// Junctions work even when creating a symbolic link needs elevation.
	for _, link := range []string{"app\\conf", "other"} {
		cmd := exec.Command("cmd.exe", "/d", "/c", "mklink", "/j", "app\\via-"+filepath.Base(link), link)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}

	_, err := checkConfigDestination(dir, "", "via-other/dev.json")
	require.ErrorContains(t, err, "outside")

	dest, err := checkConfigDestination(dir, "", "via-conf/dev.json")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, "conf", "dev.json"), dest.path)
}
