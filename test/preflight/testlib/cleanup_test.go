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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/flyerr"
)

// Ensure a reset during app creation only retries the same name after a confirmed 404.
func TestAppCreateStreamReset(t *testing.T) {
	for _, tc := range []struct {
		status, attempts, exit int
	}{
		{http.StatusNotFound, 2, 0},
		{http.StatusOK, 1, 1},
		{http.StatusForbidden, 1, 1},
		{http.StatusUnauthorized, 1, 1},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/v1/apps/test-app" {
					t.Errorf("unexpected probe: %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, `{"name":"test-app"}`)
			}))
			defer server.Close()
			t.Setenv("FLY_FLAPS_BASE_URL", server.URL)
			bin := filepath.Join(t.TempDir(), "fly")
			require.NoError(t, os.WriteFile(bin, []byte(`#!/bin/sh
[ "$*" = "apps create test-app --org test-org --machines" ] || exit 2
[ -f attempted ] && exit 0
echo 'Error: Post "https://api.machines.dev/v1/apps?wait=true": stream error: stream ID 1; INTERNAL_ERROR; received from peer' >&2
echo yes > attempted
exit 1
`), 0700))
			f := newLocalEnv(t, bin)
			f.orgSlug = "test-org"
			f.Setenv("FLY_FLAPS_BASE_URL", server.URL)
			f.Setenv("FLY_ACCESS_TOKEN", "fake")
			result := f.createAppMachines("test-app", 0)
			require.Equal(t, tc.exit, result.ExitCode())
			require.Len(t, f.history.snapshot(), tc.attempts)
		})
	}
}

// Ensure a hung foreground command fails before the package timeout, even
// through a retry view, and real cleanup can still run in the reserved time.
func TestAppCleanupAfterCommandDeadline(t *testing.T) {
	const helper = "FLY_PREFLIGHT_DEADLINE_TEST_BIN"
	if bin := os.Getenv(helper); bin != "" {
		f := newLocalEnv(t, bin)
		f.Setenv("LOG", bin+".log")
		retry := f.Collect(new(assert.CollectT))
		retry.CleanupApp("owned")
		res := retry.FlyBestEffort(time.Minute, "deploy")
		require.Equal(t, -1, res.ExitCode())
		require.Contains(t, res.StdErrString(), "reserving time for cleanup")
		// A failed Postgres create can require an immediate cleanup before
		// the test body exits. It may also use the remaining time.
		require.NoError(t, f.destroyApp("failed-create", 3*time.Second))
		// Starting another command after the cutoff must fail immediately.
		f.Fly("orgs list --json")

		return
	}

	bin := filepath.Join(t.TempDir(), "fly")
	require.NoError(t, os.WriteFile(bin, []byte(`#!/bin/sh
echo "$*" >> "$LOG"
if [ "$1" = deploy ]; then exec /bin/sleep 12; fi
`), 0700))
	exe, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^"+t.Name()+"$", "-test.timeout=6s", "-test.v")
	cmd.Env = append(cmd.Environ(), helper+"="+bin)
	output, err := cmd.CombinedOutput()
	require.Error(t, err)
	require.NotContains(t, string(output), "panic: test timed out", "%s", output)
	require.Contains(t, string(output), "command exceeded its deadline")
	require.Contains(t, string(output), "orgs list --json")
	log, err := os.ReadFile(bin + ".log")
	require.NoError(t, err)
	require.Equal(t, "deploy\napps destroy --yes failed-create\napps destroy --yes owned\n", string(log))
}

func TestAppCleanupReportsTimeoutBeforePackageDeadline(t *testing.T) {
	const fakeFlyEnv = "FLY_PREFLIGHT_FAKE_CLEANUP_BINARY"
	if fakeFly := os.Getenv(fakeFlyEnv); fakeFly != "" {
		f := newLocalEnv(t, fakeFly)
		f.noHistoryOnFail = true
		f.Setenv("FLY_FLAPS_BASE_URL", os.Getenv("FLY_FLAPS_BASE_URL"))
		f.Setenv("FLY_ACCESS_TOKEN", "fake")
		t.Setenv("FLY_PREFLIGHT_TEST_APP_PREFIX", "preflight-cleanup-test")
		t.Cleanup(func() {
			require.Len(t, f.history.snapshot(), 1, "cleanup must not repeat the destroy")
			t.Log("remaining cleanup ran")
		})
		f.CreateRandomAppName()
		return
	}

	testBin, err := os.Executable()
	require.NoError(t, err)
	testName := t.Name()

	for _, tc := range []struct {
		name, shell, want string
		status            int
		stallFirst        bool
	}{
		{"success", "exit 0", "", 0, false},
		{"stuck subprocess", "exec /bin/sleep 4", "command exceeded its deadline:", 200, false},
		{"lost response", "exec /bin/sleep 4", "", 404, false},
		{"CLI deadline", fmt.Sprintf("exit %d", flyerr.ExitCodeDeadlineExceeded), "checking app (HTTP 403 Forbidden)", 403, false},
		{"already gone", "exit 1", "", 404, false},
		{"still exists", "exit 1", "app name is still taken", 200, false},
		{"read failed", "exit 1", "checking app (HTTP 401 Unauthorized)", 401, false},
		{"probe timeout then gone", "exit 1", "", 404, true},
		{"probe timeout then taken", "exit 1", "app name is still taken", 200, true},
		{"probe timeout then forbidden", "exit 1", "checking app (HTTP 403 Forbidden)", 403, true},
		{"probe timeout then unauthorized", "exit 1", "checking app (HTTP 401 Unauthorized)", 401, true},
		{"both probes time out", "exit 1", "checking app", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				read := reads.Add(1)
				if r.Method != "GET" || !strings.HasPrefix(r.URL.Path, "/v1/apps/preflight-cleanup-test-") {
					t.Errorf("unexpected cleanup probe: %s %s", r.Method, r.URL.Path)
				}
				if tc.stallFirst && (read == 1 || tc.status == 0) {
					<-r.Context().Done()
					return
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

			if tc.stallFirst {
				require.EqualValues(t, 2, reads.Load(), "%s", output)
			} else if tc.status == 0 {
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
				if tc.status == http.StatusForbidden {
					require.NotContains(t, string(output), "app name is still taken")
				}
				require.Contains(t, string(output), "destroy started for preflight-cleanup-test-")
			}
			require.Contains(t, string(output), "remaining cleanup ran")
		})
	}
}

// Ensure launch cleans up the confirmed app, including a renamed app whose
// deploy failed, without touching a config-only name or an app in another org.
func TestLaunchAppCleanup(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "fly")
	require.NoError(t, os.WriteFile(bin, []byte(`#!/bin/sh
case "$1" in
launch)
  case "$3" in
    invalid) exit 1 ;;
    lost) echo "create response lost" >&2; exit 1 ;;
    foreign) echo "Created app 'foreign' in organization 'another-org'"; exit 1 ;;
    original) echo "Created app 'original-suffix' in organization 'test-org'"; exit 1 ;;
    *) echo "Created app '$3' in organization 'test-org'" ;;
  esac ;;
apps) echo "$*" >> "$LOG" ;;
*) exit 2 ;;
esac
`), 0700))
	log := filepath.Join(t.TempDir(), "deletes")
	t.Run("launch", func(t *testing.T) {
		f := newLocalEnv(t, bin)
		f.orgSlug = "test-org"
		f.Setenv("LOG", log)
		f.WriteFlyToml("app = %q", f.RandomAppName())
		require.NotZero(t, f.LaunchApp("--name invalid").ExitCode())
		require.NotZero(t, f.LaunchApp("--name lost").ExitCode())
		require.NotZero(t, f.LaunchApp("--name foreign").ExitCode())
		require.NotZero(t, f.LaunchApp("--name original").ExitCode())
		f.LaunchApp("--name created").AssertSuccessfulExit()
	})
	got, err := os.ReadFile(log)
	require.NoError(t, err)
	require.Equal(t, "apps destroy --yes created\napps destroy --yes original-suffix\n", string(got))
}

// Ensure a stalled verification after a successful one reports its phase and stops before the package deadline.
func TestPreflightOrgDeadline(t *testing.T) {
	const helper = "FLY_PREFLIGHT_TEST_ORG_BIN"
	if bin := os.Getenv(helper); bin != "" {
		f := newLocalEnv(t, bin)
		f.orgSlug = "fixture"
		f.verifyTestOrgExists(time.Second)
		t.Log("first verification finished")
		f.Setenv("STALL", "yes")
		f.verifyTestOrgExists(time.Second)
		t.Fatal("verification continued after timeout")
	}
	bin := filepath.Join(t.TempDir(), "flyctl")
	require.NoError(t, os.WriteFile(bin, []byte(`#!/bin/sh
test "$FLY_PREFLIGHT_ORG_CHECK" = 1 || exit 21
if test "$STALL" = yes; then exec /bin/sleep 40; fi
echo '{"fixture":"Fixture"}'
`), 0700))
	exe, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.Command(exe, "-test.v", "-test.run=^TestPreflightOrgDeadline$", "-test.timeout=12s")
	cmd.Env = append(os.Environ(), helper+"="+bin)
	output, err := cmd.CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(output), "first verification finished")
	require.Contains(t, string(output), "verifying preflight organization")
	require.NotContains(t, string(output), "panic: test timed out")
}
