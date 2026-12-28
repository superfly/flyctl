package launch

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/state"
)

// Exercise the CLI config loader and the launch workflow with fake services.
func (e *manifestEnv) launchWithConfig(t *testing.T, dir string, args ...string) (string, string, error) {
	t.Helper()
	cwd, err := os.Getwd()
	require.NoError(t, err)
	args = append(args, "--no-deploy", "--yes", "--name", "new-app", "--org", "personal")
	ctx, out, stderr := e.launchContext(t, dir, args...)
	ctx = state.WithWorkingDirectory(ctx, cwd)
	ctx = config.NewContext(ctx, &config.Config{Tokens: tokens.Parse("test-token")})
	ctx = logger.NewContext(ctx, logger.New(stderr, logger.Info, false))
	t.Setenv("FLY_TRACE_COLLECTOR_URL", "127.0.0.1")
	ctx, err = command.LoadAppConfigIfPresent(ctx)
	require.NoError(t, err)
	err = run(ctx)

	return out.String(), stderr.String(), err
}

// A successful exit alone isn't enough: joining --path to an absolute -c
// can silently write a second config.
func TestLaunchConfigPath(t *testing.T) {
	for _, tc := range []struct {
		name, input, output, format, wantErr string
	}{
		{"nested", "app/conf/dev.toml", "conf/dev.toml", "", ""},
		{"symlink parent", "app/conf/dev.toml", "conf/dev.toml", "", ""},
		{"symlink conversion", "app/conf/dev.toml", "conf/dev.json", "--json", ""},
		{"relative template", "new/conf/dev.toml", "new/conf/dev.toml", "", ""},
		{"template collision", "dev.toml", "dev.toml", "", "already exists"},
		{"relative in place", "app/conf/dev.toml", "conf/dev.toml", "", ""},
		{"relative conversion", "app/conf/dev.toml", "conf/dev.json", "--json", ""},
		{"relative collision", "app/conf/dev.toml", "conf/dev.yaml", "--yaml", "already exists"},
		{"no extension", "app/conf/dev", "conf/dev", "", ""},
		{"convert", "app/conf/dev.toml", "conf/dev.json", "--json", ""},
		{"outside", "app-other/dev.toml", "", "", "outside"},
		{"existing output", "app/conf/dev.toml", "conf/dev.yaml", "--yaml", "already exists"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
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

			cwd, arg := root, input
			switch tc.name {
			case "relative template", "template collision":
				arg = tc.input
			case "relative in place":
				cwd, arg = dir, "../app/conf/dev.toml"
			case "relative conversion", "relative collision":
				cwd, arg = dir, "./conf/dev.toml"
			case "symlink parent", "symlink conversion":
				require.NoError(t, os.Mkdir(filepath.Join(dir, "conf", "sub"), 0o755))
				symlinkConfigDir(t, "conf/sub", filepath.Join(dir, "link"))
				arg = dir + "/link/../dev.toml"
				if runtime.GOOS == "windows" {
					// Windows consumes .. before following link. Both spellings
					// must select the same conf/dev.toml the loader reads.
					arg = dir + "/link/../conf/dev.toml"
				}
			}

			t.Chdir(cwd)
			env := newManifestEnv()
			args := []string{"-c", arg}
			if tc.format != "" {
				args = append(args, tc.format)
			}
			out, stderr, err := env.launchWithConfig(t, dir, args...)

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
			require.Contains(t, out, "Wrote config file "+output)
			require.Contains(t, out, "\nSet `--config` to "+filepath.FromSlash(tc.output))
			require.Contains(t, stderr, "Validating "+output)
		})
	}
}

// --image needs no source tree. The output directory, including --path
// itself, may be missing until launch writes the config.
func TestLaunchNewConfigDirectory(t *testing.T) {
	for _, tc := range []struct {
		name, output string
		args         []string
	}{
		{"default", "fly.toml", nil},
		{"json", "fly.json", []string{"--json"}},
		{"yaml", "fly.yaml", []string{"--yaml"}},
		{"template", "conf/dev.toml", []string{"-c", "conf/dev.toml"}},
		{"template with dot dot", "conf/dev.toml", []string{"-c", "conf/unused/../dev.toml"}},
		{"converted template", "conf/dev.json", []string{"--config", "conf/dev.toml", "--json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			dir := filepath.Join(root, "new", "app")
			const original = "app = 'old'\n[env]\nKEPT = 'yes'\n"
			writeFiles(t, root, map[string]string{"conf/dev.toml": original})
			require.NoError(t, os.Mkdir("conf/unused", 0o755))

			env := newManifestEnv()
			_, _, err := env.launchWithConfig(t, dir, append(tc.args, "--image", "nginx")...)
			require.NoError(t, err)
			require.Len(t, env.created, 1)
			cfg, err := appconfig.LoadConfig(filepath.Join(dir, tc.output))
			require.NoError(t, err)
			require.Equal(t, "new-app", cfg.AppName)
			require.Equal(t, "nginx", cfg.Build.Image)
			if filepath.Dir(tc.output) == "conf" {
				require.Equal(t, "yes", cfg.Env["KEPT"])
			}
			data, err := os.ReadFile("conf/dev.toml")
			require.NoError(t, err)
			require.Equal(t, original, string(data))
		})
	}
}

func symlinkConfigDir(t *testing.T, target, link string) {
	t.Helper()
	err := os.Symlink(target, link)
	// ERROR_PRIVILEGE_NOT_HELD on Windows without developer mode or elevation.
	if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
		t.Skip(err)
	}
	require.NoError(t, err)
}

func TestLaunchNewDirectoryRedirected(t *testing.T) {
	for _, exists := range []bool{false, true} {
		root := t.TempDir()
		link := filepath.Join(root, "new")
		dir := filepath.Join(link, "app")
		if exists {
			require.NoError(t, os.Mkdir(filepath.Join(root, "original"), 0o755))
			symlinkConfigDir(t, "original", link)
		}
		dest, err := checkConfigDestination(dir, "", "fly.json")
		require.NoError(t, err)
		require.NoDirExists(t, dir)
		if exists {
			require.NoError(t, os.Remove(link))
		}
		require.NoError(t, os.Mkdir(filepath.Join(root, "other"), 0o755))
		symlinkConfigDir(t, "other", link)
		require.Error(t, dest.write([]byte("{}")))
		require.NoDirExists(t, filepath.Join(root, "other", "app"))
		require.NoDirExists(t, filepath.Join(root, "original", "app"))
	}
}

func TestLaunchConfigConversionCollision(t *testing.T) {
	for _, tc := range []struct {
		input, output string
		args          []string
	}{
		{"conf/dev.toml", "conf/dev.json", []string{"--config", "conf/dev.toml", "--json"}},
		{"fly.toml", "fly.json", []string{"--copy-config", "--json"}},
	} {
		t.Run(tc.input, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			writeFiles(t, dir, dockerfileApp)
			const original = "app = 'old'\n"
			files := map[string]string{tc.input: original, tc.output: "unrelated"}
			writeFiles(t, dir, files)

			env := newManifestEnv()
			out, _, err := env.launchWithConfig(t, dir, tc.args...)
			require.ErrorContains(t, err, "already exists")
			require.Empty(t, env.created)
			require.NotContains(t, out, "Wrote config file")
			for name, want := range files {
				data, err := os.ReadFile(name)
				require.NoError(t, err)
				require.Equal(t, want, string(data))
			}
		})
	}
}

func TestLaunchSavedManifestDoesNotReplaceDiscoveredConfig(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeFiles(t, dir, dockerfileApp)
	env := newManifestEnv()
	manifest, _, err := env.launchWithConfig(t, dir, "--manifest")
	require.NoError(t, err)
	const other = `{"app":"other-app"}`
	writeFiles(t, dir, map[string]string{"plan.json": manifest, "fly.json": other})

	_, _, err = env.launchWithConfig(t, dir, "--from-manifest", "plan.json", "--json")
	require.ErrorContains(t, err, "already exists")
	require.Empty(t, env.created)
	data, err := os.ReadFile("fly.json")
	require.NoError(t, err)
	require.Equal(t, other, string(data))
}

func TestLaunchDoesNotOverwriteHardLinkedTemplate(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	dir := filepath.Join(root, "app")
	writeFiles(t, dir, dockerfileApp)
	const original = "app = 'old'\n"
	writeFiles(t, root, map[string]string{"dev.toml": original})
	require.NoError(t, os.Link("dev.toml", filepath.Join(dir, "dev.toml")))

	env := newManifestEnv()
	_, _, err := env.launchWithConfig(t, dir, "-c", "dev.toml")
	require.ErrorContains(t, err, "already exists")
	require.Empty(t, env.created)
	data, err := os.ReadFile("dev.toml")
	require.NoError(t, err)
	require.Equal(t, original, string(data))
}

func TestConfigChangedDuringLaunch(t *testing.T) {
	for _, change := range []string{"replaced", "edited", "created"} {
		t.Run(change, func(t *testing.T) {
			dir := t.TempDir()
			writeFiles(t, dir, map[string]string{"dev.toml": "original"})
			input := filepath.Join(dir, "dev.toml")
			output := input
			if change == "created" {
				output = filepath.Join(dir, "dev.yaml")
			}
			dest, err := checkConfigDestination(dir, input, output)
			require.NoError(t, err)

			if change == "replaced" {
				require.NoError(t, os.Rename(input, input+".saved"))
			}
			require.NoError(t, os.WriteFile(output, []byte("unrelated"), 0o600))
			require.Error(t, dest.write([]byte("new config")))
			data, err := os.ReadFile(output)
			require.NoError(t, err)
			require.Equal(t, "unrelated", string(data))
		})
	}
}

func TestLaunchDeployHintWithPath(t *testing.T) {
	for _, tc := range []struct {
		name          string
		flask, custom bool
	}{
		{"scanner with converted config", true, true},
		{"scanner with default config", true, false},
		{"default config", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			dir := filepath.Join(root, "my $app")
			files := dockerfileApp
			if tc.flask {
				files = map[string]string{
					"app.py":           "from flask import Flask\napp = Flask(__name__)\n",
					"requirements.txt": "Flask\ngunicorn\n",
				}
			}
			writeFiles(t, dir, files)
			var args []string
			want := "`fly deploy` in " + dir
			if tc.custom {
				writeFiles(t, dir, map[string]string{"conf/dev.toml": "app = 'my-app'\n"})
				args = []string{"--config", filepath.Join(dir, "conf", "dev.toml"), "--json"}
				want += "\nSet `--config` to " + filepath.Join("conf", "dev.json")
			}

			out, _, err := newManifestEnv().launchWithConfig(t, dir, args...)
			require.NoError(t, err)
			require.Contains(t, out, want)
			require.FileExists(t, filepath.Join(dir, "Dockerfile"))
			if tc.custom {
				require.FileExists(t, filepath.Join(dir, "conf", "dev.json"))
			}
			if tc.flask {
				require.Contains(t, out, "Modify it to fit your needs")
				require.NotContains(t, out, "Your app is ready!")
			}
		})
	}
}

// A config relative to the app directory would point to a different file
// when following the scanner's instruction to run from the workspace root.
func TestLaunchWorkspaceDeployHint(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	dir := filepath.Join(root, "web")
	writeFiles(t, dir, dockerfileApp)
	writeFiles(t, dir, map[string]string{"dev.toml": "app = 'my-app'\n"})
	input := filepath.Join(dir, "dev.toml")
	env := newManifestEnv()
	cfg, err := appconfig.LoadConfig(input)
	require.NoError(t, err)
	env.config = cfg
	res, err := env.buildManifestIn(t, dir, "--config", input, "--no-deploy")
	require.NoError(t, err)
	res.cache.sourceInfo.DeployFromWorkspaceRoot = true
	res.cache.sourceInfo.DeployDocs = "Deploy from the workspace root with --config and --dockerfile."

	out, err := launchPlan(t, res)
	require.NoError(t, err)
	require.Contains(t, out, res.cache.sourceInfo.DeployDocs)
	require.Contains(t, out, "Set `--config` to "+input)
	require.NotContains(t, out, "`fly deploy` in "+dir)
}
