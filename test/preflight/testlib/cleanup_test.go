//go:build integration && !windows

package testlib

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/flyerr"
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

	testBin, err := os.Executable()
	require.NoError(t, err)
	testName := t.Name()

	for _, tc := range []struct {
		name, shell, want string
	}{
		{"stuck subprocess", "exec /bin/sleep 4", "command exceeded its deadline:"},
		{"CLI deadline", fmt.Sprintf("exit %d", flyerr.ExitCodeDeadlineExceeded), "app cleanup timed out for"},
		{"ordinary error", "exit 1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeFly := filepath.Join(t.TempDir(), "fly")
			script := fmt.Sprintf(`#!/bin/sh
if [ "$1 $2 $3" = "apps destroy --yes" ]; then
	echo "destroy started for $4" >&2
	%s
fi
exit 2
`, tc.shell)
			require.NoError(t, os.WriteFile(fakeFly, []byte(script), 0o700))

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, testBin, "-test.run=^"+testName+"$", "-test.timeout=3s", "-test.v")
			cmd.Env = append(cmd.Environ(), fakeFlyEnv+"="+fakeFly)
			output, err := cmd.CombinedOutput()

			if tc.want == "" {
				require.NoError(t, err, "%s", output)
			} else {
				require.Error(t, err, "%s", output)
				require.NotContains(t, string(output), "panic: test timed out")
				require.Contains(t, string(output), tc.want)
				require.Contains(t, string(output), "destroy started for preflight-cleanup-test-")
			}
			require.Contains(t, string(output), "remaining cleanup ran")
		})
	}
}
