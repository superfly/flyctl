//go:build integration && !windows

package testlib

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAppCleanupReportsTimeoutBeforePackageDeadline(t *testing.T) {
	const fakeFlyEnv = "FLY_PREFLIGHT_FAKE_CLEANUP_BINARY"
	if fakeFly := os.Getenv(fakeFlyEnv); fakeFly != "" {
		f := newLocalEnv(t, fakeFly)
		f.noHistoryOnFail = true
		t.Setenv("FLY_PREFLIGHT_TEST_APP_PREFIX", "preflight-cleanup-test")
		t.Cleanup(func() { t.Log("remaining cleanup ran") })
		f.CreateRandomAppName()
		return
	}

	fakeFly := filepath.Join(t.TempDir(), "fly")
	require.NoError(t, os.WriteFile(fakeFly, []byte(`#!/bin/sh
if [ "$1 $2 $3" = "apps destroy --yes" ]; then
	echo "destroy started for $4" >&2
	exec /bin/sleep 4
fi
exit 1
`), 0o700))

	testBin, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, testBin, "-test.run=^"+t.Name()+"$", "-test.timeout=3s")
	cmd.Env = append(cmd.Environ(), fakeFlyEnv+"="+fakeFly)
	output, err := cmd.CombinedOutput()

	require.Error(t, err, "%s", output)
	require.NotContains(t, string(output), "panic: test timed out")
	require.Contains(t, string(output), "command exceeded its deadline:")
	require.Contains(t, string(output), "destroy started for preflight-cleanup-test-")
	require.Contains(t, string(output), "remaining cleanup ran")
}
