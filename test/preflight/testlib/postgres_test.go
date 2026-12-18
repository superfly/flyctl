//go:build integration && !windows

package testlib

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Exercise the actual subprocess deadline and test cleanup without a Fly account.
func TestPGCreate(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "fake")
	require.NoError(t, os.WriteFile(bin, []byte(`#!/bin/sh
case "$1 $2" in
"apps destroy")
  [ "$4" = "$(cat owned)" ] || exit 77
  if [ "$MODE" = cleanup ]; then echo "delete refused" >&2; exit 1; fi
  echo "$4" > removed
  exit 0 ;;
"pg create")
  if [ "$MODE" = collision ]; then echo "Name has already been taken" >&2; exit 1; fi
  if [ -f owned ]; then
    [ -f removed ] && [ "$(cat removed)" = "$(cat owned)" ] && [ "$6" != "$(cat owned)" ] || exit 78
  fi
  if [ "$MODE" = wrong ]; then echo "Created app $6-other"; echo "volume not found" >&2; exit 1; fi
  echo "Created app $6"
  echo "$6" > owned
  if [ "$MODE" = restarting ]; then
    cat health >&2
    if [ ! -f removed ]; then exec /bin/sleep 10; fi
    # The second attempt must be allowed to recover.
    /bin/sleep 0.1
    exit 0
  fi
  if [ -f removed ] && [ "$MODE" != exhausted ]; then exit 0; fi
  case "$MODE" in
    deadline) exec /bin/sleep 10 ;;
    consul) echo "failed to run enable_postgres_consul: server returned a non-200 status code: 504" >&2 ;;
    permanent) echo "not authorized" >&2 ;;
    early) echo "failed to assign IP" >&2 ;;
    cli) exit 126 ;;
    consulTimeout) echo "failed to run enable_postgres_consul: Timeout on EnablePostgresConsul.consulUrl" >&2 ;;
    cleanup|exhausted) echo "volume not found" >&2 ;;
    success) exit 0 ;;
    *) exit 79 ;;
  esac
  exit 1 ;;
*) exit 80 ;;
esac
`), 0700))

	for _, tc := range []struct {
		mode, wantErr string
		creates       int
	}{
		{"success", "", 1},
		{"deadline", "", 2},
		{"cli", "", 2},
		{"restarting", "", 2},
		{"consulTimeout", "", 2},
		{"early", "failed to assign IP", 1},
		{"wrong", "app creation unconfirmed", 1},
		{"consul", "", 2},
		{"collision", "Name has already been taken", 1},
		{"permanent", "not authorized", 1},
		{"cleanup", "delete refused", 1},
		{"exhausted", "attempt 3/3", 3},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			f := newLocalEnv(t, bin)
			f.orgSlug, f.primaryRegion = "test-org", "ord"
			f.Setenv("MODE", tc.mode)
			t.Cleanup(func() {
				history := f.history.snapshot()
				if tc.mode == "collision" || tc.mode == "wrong" {
					require.Len(t, history, 1, "never destroy someone else's app")
					return
				}
				require.Len(t, history, 2*tc.creates)
				for i := 0; i < len(history); i += 2 {
					create, destroy := history[i], history[i+1]
					require.Equal(t, []string{"pg", "create", "--org", "test-org", "--name"}, create.args[:5])
					require.Equal(t, []string{"apps", "destroy", "--yes", create.args[5]}, destroy.args)
				}
			})
			options := "--initial-cluster-size 1"
			if tc.mode == "restarting" {
				options = "--flex --initial-cluster-size 3"
				require.NoError(t, os.WriteFile(filepath.Join(f.workDir, "health"), []byte(pgRestartLog()), 0600))
			}
			if tc.mode == "cleanup" {
				// App visibility can lag creation. A second 404 would not
				// prove that the failed delete actually reached the API.
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					t.Error("unexpected read after failed Postgres cleanup")
					http.NotFound(w, r)
				}))
				defer server.Close()
				t.Setenv("FLY_FLAPS_BASE_URL", server.URL)
				f.Setenv("FLY_FLAPS_BASE_URL", server.URL)
				f.Setenv("FLY_ACCESS_TOKEN", "fake")
			}
			name, err := f.createPostgres(options, time.Second)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Empty(t, name)
				return
			}
			require.NoError(t, err)
			history := f.history.snapshot()
			if tc.mode == "restarting" {
				require.Contains(t, history[0].StdErrString(), "left started 3 times")
				require.NotContains(t, history[0].StdErrString(), "deadline")
			}
			require.Len(t, history, 2*tc.creates-1, "leave the successful app running for assertions")
			require.Equal(t, history[len(history)-1].args[5], name)
		})
	}
}

const pgStarted = "  Waiting for abc to become healthy (started, 0/3)\n"
const pgStarting = "  Waiting for abc to become healthy (starting, 0/3)\n"

func pgRestartLog() string {
	return strings.Repeat(strings.Repeat(pgStarted, 20)+pgStarting, 3)
}

func TestPGCreateStartup(t *testing.T) {
	for _, tc := range []struct {
		name, log string
		stalled   bool
	}{
		{"restarts", pgRestartLog(), true},
		{"slow start", strings.Repeat(pgStarted, 180), false},
		{"early restarts", strings.Repeat(pgStarted+pgStarting, 3) + strings.Repeat(pgStarted, 80), false},
		{"progress", strings.Replace(pgRestartLog(), "0/3", "1/3", 1), false},
		{"other checks", strings.Replace(pgRestartLog(), "0/3", "1/2", 1), false},
		{"one long restart", strings.Repeat(pgStarted, 80) + strings.Repeat(pgStarting, 8), false},
		{"different Machines", strings.Replace(pgRestartLog(), "abc to become healthy (starting", "def to become healthy (starting", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, stop := context.WithCancelCause(t.Context())
			defer stop(nil)
			w := pgStartup{stop: stop}
			// The subprocess can split a progress line across writes.
			for i := 0; i < len(tc.log); i += 37 {
				_, _ = w.Write([]byte(tc.log[i:min(i+37, len(tc.log))]))
			}
			require.Equal(t, tc.stalled, ctx.Err() != nil)
		})
	}
}
