//go:build integration && firstlaunch

package preflight

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/test/preflight/testlib"
)

// Run serially, outside the regular preflight shards. Each fresh app gets
// exactly one launch, including the build and rollout.
func TestFirstLaunch(t *testing.T) {
	for _, starter := range []string{"nuxt", "flask", "django", "sveltekit"} {
		t.Run(starter, func(t *testing.T) {
			project := t.TempDir()
			phase := "fixture"
			var launch *testlib.FlyctlResult
			t.Cleanup(func() {
				if dir := os.Getenv("FLY_FIRST_LAUNCH_ARTIFACTS"); t.Failed() && dir != "" {
					saveLaunchFailure(t, filepath.Join(dir, starter), project, phase, launch)
				}
			})
			require.NoError(t, copyFixtureIntoWorkDir(project, "first-launch/"+starter))
			for _, file := range []string{"Dockerfile", "fly.toml"} {
				_, err := os.Lstat(filepath.Join(project, file))
				require.ErrorIs(t, err, os.ErrNotExist, "starter must not contain %s", file)
			}

			if starter == "nuxt" || starter == "sveltekit" {
				var pkg struct{ Scripts map[string]string }
				data, err := os.ReadFile(filepath.Join(project, "package.json"))
				require.NoError(t, err)
				require.NoError(t, json.Unmarshal(data, &pkg))
				require.NotContains(t, pkg.Scripts, "start")
			}

			phase = "setup"
			f := testlib.NewTestEnvFromEnv(t)
			f.SetWorkDir(project)
			f.Setenv("PATH", os.Getenv("PATH"))
			f.Setenv("LD_LIBRARY_PATH", os.Getenv("LD_LIBRARY_PATH"))
			// Cleanup is registered for this exact name. Don't let launch add a suffix.
			app := f.CreateRandomAppName()
			phase = "launch"
			launch = f.FlyBestEffort(10*time.Minute,
				"launch --now --ha=false --no-db --no-redis --no-object-storage --force-name --name %s --org %s --region %s",
				app, f.OrgSlug(), f.PrimaryRegion())
			require.Zero(t, launch.ExitCode(), "first launch failed for %s", app)
			phase = "fly.toml"
			require.Equal(t, app, f.UnmarshalFlyToml()["app"])
			phase = "rollout"
			f.WaitForMachines(app, func(c assert.TestingT, machines []*fly.Machine) {
				if assert.Len(c, machines, 1) {
					assert.Equal(c, "started", machines[0].State)
				}
			})
			phase = "HTTP"
			checkStarterResponse(t, "https://"+app+".fly.dev/", "hello from "+starter)
			phase = "cleanup"
		})
	}
}

func checkStarterResponse(t *testing.T, url, want string) {
	t.Helper()
	client := http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Get(url)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(len(want)+1)))
	require.NoError(t, err)
	require.True(t, string(body) == want, "unexpected response from %s, wanted %q", url, want)
}

// Never upload the project directory, flyctl home or raw test transcript.
// Drop whole lines so a value containing spaces cannot survive redaction.
var sensitiveLaunchLine = regexp.MustCompile(`(?i)authorization|bearer|token|password|secret|credential|api[-_]?key|flyv1|fm[12]_|https?://\S*[@?]|[A-Za-z0-9+/=_-]{48,}`)

func saveLaunchFailure(t *testing.T, dir, project, phase string, launch *testlib.FlyctlResult) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0700))
	save := func(name, data string) {
		if token := os.Getenv("FLY_PREFLIGHT_TEST_ACCESS_TOKEN"); token != "" {
			data = strings.ReplaceAll(data, token, "[redacted]")
		}
		lines := strings.Split(data, "\n")
		for i, line := range lines {
			if sensitiveLaunchLine.MatchString(line) {
				lines[i] = "[redacted]"
			}
		}
		assert.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(strings.Join(lines, "\n")), 0600))
	}
	save("phase.txt", phase+"\n")
	if launch != nil {
		save("build.log", fmt.Sprintf("exit %d\n%s\n%s", launch.ExitCode(), launch.StdOutString(), launch.StdErrString()))
	}
	for _, name := range []string{"Dockerfile", "fly.toml", "vite.config.ts"} {
		data, err := os.ReadFile(filepath.Join(project, name))
		if os.IsNotExist(err) {
			continue // Detection may fail before either file is written.
		}
		if assert.NoError(t, err) {
			save(name, string(data))
		}
	}
}
