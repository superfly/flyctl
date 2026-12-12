//go:build !windows

package launch

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
	"go.opentelemetry.io/otel/attribute"
)

func TestIncompleteLaunchPlan(t *testing.T) {
	for _, tc := range []struct{ name, answer, outcome string }{
		{"decline", "n\r", "declined"},
		{"unavailable prompt", "", "unavailable"},
		{"resolve", "y\r", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "my-app")
			writeFiles(t, dir, dockerfileApp)
			t.Chdir(dir)
			env := newManifestEnv()
			env.rejectedRegions = []string{"rejected"}
			ctx, _, stderr := env.launchContext(t, dir, "--name", "InvalidName", "--region", "rejected", "--org", "personal", "--no-create-app", "--no-deploy")
			ios := iostreams.FromContext(ctx)
			ios.SetStdinTTY(true)
			ios.SetStdoutTTY(true)
			if tc.answer != "" {
				p, _, _ := mock.PromptIO(tc.answer)
				ios.In, ios.Out = p.In, p.Out
			}
			ctx = config.NewContext(ctx, &config.Config{Tokens: tokens.Parse("test-token")})
			ctx = logger.NewContext(ctx, logger.New(stderr, logger.Info, false))
			t.Setenv("FLY_TRACE_COLLECTOR_URL", "127.0.0.1")
			t.Setenv("PATH", t.TempDir()) // Keep the browser opener local to this test.
			confirmed := make(chan fly.CLISession, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case tc.outcome != "":
					t.Errorf("unexpected UI request %s", r.URL.Path)
					http.NotFound(w, r)
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/cli_sessions":
					var session fly.CLISession
					if err := json.NewDecoder(r.Body).Decode(&session); err != nil || session.Metadata == nil {
						t.Error("missing launch plan in session request", err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					session.ID = "test"
					session.Metadata["name"] = "corrected-app"
					session.Metadata["region"] = "ord"
					confirmed <- session
					w.WriteHeader(http.StatusCreated)
					fmt.Fprint(w, `{"id":"test"}`)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/cli_sessions/test":
					select {
					case session := <-confirmed:
						_ = json.NewEncoder(w).Encode(session)
					default:
						http.NotFound(w, r)
					}
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			fly.SetBaseURL(server.URL)
			t.Cleanup(func() { fly.SetBaseURL("") })

			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			err := run(ctx)
			if tc.outcome == "" {
				require.NoError(t, err)
				cfg := loadFlyToml(t, dir)
				require.Equal(t, "corrected-app", cfg.AppName)
				require.Equal(t, "ord", cfg.PrimaryRegion)
				return
			}
			var failure incompletePlanError
			require.ErrorAs(t, err, &failure)
			require.EqualError(t, err, "launch plan is incomplete (Launch UI "+tc.outcome+")")
			require.ElementsMatch(t, []attribute.KeyValue{
				attribute.StringSlice("launch.incomplete_plan.fields", []string{"app_name", "region"}),
				attribute.String("launch.incomplete_plan.ui_outcome", tc.outcome),
			}, failure.traceAttributes())
			require.Contains(t, flyerr.GetErrorDescription(err), "app name must consist of only lowercase letters")
			require.Contains(t, flyerr.GetErrorDescription(err), "region rejected specified on the command line")
			require.Contains(t, flyerr.GetErrorDescription(err), "failed to get placements: invalid region")
			require.Contains(t, flyerr.GetErrorSuggestion(err), "fly launch")
			require.NoFileExists(t, filepath.Join(dir, "fly.toml"))
		})
	}
}
