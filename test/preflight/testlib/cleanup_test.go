//go:build integration && !windows

package testlib

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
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
		f.Setenv("FLY_FLAPS_BASE_URL", os.Getenv("FLY_FLAPS_BASE_URL"))
		f.Setenv("FLY_ACCESS_TOKEN", "fake")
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
		status            int
	}{
		{"success", "exit 0", "", 0},
		{"stuck subprocess", "exec /bin/sleep 4", "command exceeded its deadline:", 200},
		{"lost response", "exec /bin/sleep 4", "", 404},
		{"CLI deadline", fmt.Sprintf("exit %d", flyerr.ExitCodeDeadlineExceeded), "app name is still taken", 403},
		{"already gone", "exit 1", "", 404},
		{"still exists", "exit 1", "app name is still taken", 200},
		{"read failed", "exit 1", "checking app", 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reads.Add(1)
				if r.Method != "GET" || !strings.HasPrefix(r.URL.Path, "/v1/apps/preflight-cleanup-test-") {
					t.Errorf("unexpected cleanup probe: %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, `{"error":"not found"}`)
			}))
			defer server.Close()
			t.Setenv("FLY_FLAPS_BASE_URL", server.URL)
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

			if tc.status == 0 {
				require.Zero(t, reads.Load())
			} else {
				require.EqualValues(t, 1, reads.Load(), "%s", output)
			}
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
