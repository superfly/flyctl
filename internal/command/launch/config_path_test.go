package launch

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/state"
)

// Run launch from outside --path. A successful exit alone isn't enough:
// joining --path to an absolute -c can silently write a second config.
func TestLaunchConfigPath(t *testing.T) {
	for _, tc := range []struct {
		name, input, output, format, wantErr string
	}{
		{"nested", "app/conf/dev.toml", "conf/dev.toml", "", ""},
		{"symlink parent", "app/conf/dev.toml", "conf/dev.toml", "", ""},
		{"relative template", "conf/dev.toml", "conf/dev.toml", "", ""},
		{"no extension", "app/conf/dev", "conf/dev", "", ""},
		{"convert", "app/conf/dev.toml", "conf/dev.json", "--json", ""},
		{"outside", "app-other/dev.toml", "", "", "outside"},
		{"existing output", "app/conf/dev.toml", "conf/dev.yaml", "--yaml", "already exists"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			dir := filepath.Join(root, "app")
			input := filepath.Join(root, tc.input)
			output := filepath.Join(dir, tc.output)
			const original = "app = 'old'\n[env]\nKEPT = 'yes'\n"
			writeFiles(t, dir, dockerfileApp)
			writeFiles(t, root, map[string]string{
				tc.input:            original,
				"app/fly.toml":      "unrelated",
				"app/dev.toml":      "unrelated",
				"app/conf/dev.yaml": "unrelated",
			})

			arg := input
			switch tc.name {
			case "relative template":
				arg = tc.input
			case "symlink parent":
				if runtime.GOOS == "windows" {
					t.Skip("Windows cleans .. before resolving links")
				}
				require.NoError(t, os.Mkdir(filepath.Join(dir, "conf", "sub"), 0o755))
				require.NoError(t, os.Symlink("conf/sub", filepath.Join(dir, "link")))
				arg = dir + "/link/../dev.toml"
			}

			env := newManifestEnv()
			args := []string{"-c", arg, "--no-deploy", "--yes", "--name", "new-app", "--org", "personal"}
			if tc.format != "" {
				args = append(args, tc.format)
			}
			ctx, out, stderr := env.launchContext(t, dir, args...)
			ctx = state.WithWorkingDirectory(ctx, root)
			ctx = config.NewContext(ctx, &config.Config{Tokens: tokens.Parse("test-token")})
			ctx = logger.NewContext(ctx, logger.New(stderr, logger.Info, false))
			t.Setenv("FLY_TRACE_COLLECTOR_URL", "127.0.0.1")
			ctx, err := command.LoadAppConfigIfPresent(ctx)
			require.NoError(t, err)
			err = run(ctx)

			for _, name := range []string{"fly.toml", "dev.toml", "conf/dev.yaml"} {
				data, err := os.ReadFile(filepath.Join(dir, name))
				require.NoError(t, err)
				require.Equal(t, "unrelated", string(data))
			}
			if input != output {
				data, err := os.ReadFile(input)
				require.NoError(t, err)
				require.Equal(t, original, string(data))
			}
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Empty(t, env.created)
				return
			}

			require.NoError(t, err)
			require.Len(t, env.created, 1)
			written, err := appconfig.LoadConfig(output)
			require.NoError(t, err)
			require.Equal(t, "new-app", written.AppName)
			require.Equal(t, "yes", written.Env["KEPT"])
			require.NoFileExists(t, filepath.Join(dir, output))
			if filepath.IsAbs(arg) {
				require.Contains(t, out.String(), "Wrote config file "+output)
				require.Contains(t, out.String(), "with -c "+filepath.FromSlash(tc.output))
			}
			require.Contains(t, stderr.String(), "Validating "+output)
		})
	}
}

func TestAbsoluteConfigChangedDuringLaunch(t *testing.T) {
	for _, name := range []string{"dev.toml", "dev.yaml"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeFiles(t, dir, map[string]string{"dev.toml": "original"})
			input, output := filepath.Join(dir, "dev.toml"), filepath.Join(dir, name)
			dest, err := checkAbsoluteConfig(dir, input, output)
			require.NoError(t, err)

			if input == output {
				require.NoError(t, os.Rename(input, input+".saved"))
			}
			writeFiles(t, dir, map[string]string{name: "unrelated"})
			require.Error(t, dest.write([]byte("new config")))
			data, err := os.ReadFile(output)
			require.NoError(t, err)
			require.Equal(t, "unrelated", string(data))
		})
	}
}

func TestLaunchScannerDeployDocsWithAbsoluteConfig(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeFiles(t, dir, map[string]string{
		"app.py":           "from flask import Flask\napp = Flask(__name__)\n",
		"requirements.txt": "Flask\ngunicorn\n",
		"conf/dev.toml":    "app = 'my-app'\n",
	})
	input := filepath.Join(dir, "conf", "dev.toml")
	cfg, err := appconfig.LoadConfig(input)
	require.NoError(t, err)
	env := newManifestEnv()
	env.config = cfg

	res, err := env.buildManifestIn(t, dir, "--config", input, "--json", "--no-deploy")
	require.NoError(t, err)
	out, err := launchPlan(t, res)
	require.NoError(t, err)
	output := filepath.Join(dir, "conf", "dev.json")
	require.FileExists(t, output)
	require.Contains(t, out, "Modify it to fit your needs")
	require.Contains(t, out, "set `--config` to "+output)
	require.NotContains(t, out, "Your app is ready!")
}
