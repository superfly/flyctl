package launch

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/iostreams"
)

// launchFrom runs the whole of a headless fly launch over files, short of
// deploying: plan, launch state, then Launch, which creates the app and
// writes fly.toml and the files the scanner generates.
func (e *manifestEnv) launchFrom(t *testing.T, files map[string]string, args ...string) (manifestResult, string, error) {
	t.Helper()

	res, err := e.buildManifestFrom(t, "my-app", files, append([]string{"--no-deploy"}, args...)...)
	require.NoError(t, err)

	out, err := launchPlan(t, res)

	return res, out, err
}

// launchPlan launches a plan buildManifest made, returning what it printed.
func launchPlan(t *testing.T, res manifestResult) (string, error) {
	t.Helper()

	out, _, err := launchPlanOutput(t, res)
	return out, err
}

func launchPlanOutput(t *testing.T, res manifestResult) (string, string, error) {
	t.Helper()

	ios, _, out, stderr := iostreams.Test()
	ctx := iostreams.NewContext(res.ctx, ios)

	state, err := stateFromManifest(ctx, *res.manifest, res.cache, &recoverableErrorBuilder{})
	require.NoError(t, err)

	err = state.Launch(ctx)

	return out.String(), stderr.String(), err
}

func loadFlyToml(t *testing.T, dir string) *appconfig.Config {
	t.Helper()

	cfg, err := appconfig.LoadConfig(filepath.Join(dir, "fly.toml"))
	require.NoError(t, err)

	return cfg
}

func TestLaunchGoApp(t *testing.T) {
	env := newManifestEnv()
	res, out, err := env.launchFrom(t, goApp, "--org", "personal", "--build-target", "builder")
	require.NoError(t, err)

	require.Len(t, env.created, 1)
	assert.Equal(t, "my-app", env.created[0].Name)
	assert.Equal(t, "personal", env.created[0].Org)
	assert.Contains(t, out, "Created app 'my-app' in organization 'personal'")
	assert.Contains(t, out, "Hostname: my-app.fly.dev")

	cfg := loadFlyToml(t, res.dir)
	assert.Equal(t, "my-app", cfg.AppName)
	assert.Equal(t, "ord", cfg.PrimaryRegion)
	require.NotNil(t, cfg.HTTPService)
	assert.Equal(t, 8080, cfg.HTTPService.InternalPort)
	assert.True(t, cfg.HTTPService.ForceHTTPS)
	assert.Equal(t, "8080", cfg.Env["PORT"])
	require.NotNil(t, cfg.Build)
	assert.Equal(t, "1.22", cfg.Build.Args["GO_VERSION"])
	assert.Equal(t, "builder", cfg.DockerBuildTarget())
	require.Len(t, cfg.Compute, 1)
	assert.Equal(t, "1gb", cfg.Compute[0].Memory)

	// The Go scanner brings its own Dockerfile.
	dockerfile, err := os.ReadFile(filepath.Join(res.dir, "Dockerfile"))
	require.NoError(t, err)
	assert.Contains(t, string(dockerfile), "ARG GO_VERSION")
	// Without a .gitignore to build from, the generated Dockerfile gets the
	// default .dockerignore.
	dockerignore, err := os.ReadFile(filepath.Join(res.dir, ".dockerignore"))
	require.NoError(t, err)
	assert.Equal(t, "fly.toml\n.git\n", string(dockerignore))

	// fly.toml is valid for fly deploy.
	require.NoError(t, cfg.SetMachinesPlatform())
	err, extra := cfg.Validate(res.ctx)
	assert.NoError(t, err, extra)
}

func TestPhoenixProjectCodeRunsOnlyDuringLaunch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses an executable shell fixture")
	}

	dir := filepath.Join(t.TempDir(), "my-app")
	callerDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "executed")
	binDir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"mix.exs":  `{:phoenix, "~> 1.7.9"}`,
		"mix.lock": `%{"phoenix": {:hex, :phoenix, "1.7.18"}}`,
	})
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "mix"), []byte("#!/bin/sh\nprintf '%s\\n' \"$PWD\" >> \"$MARKER\"\n[ \"$PWD\" = \"$PROJECT_DIR\" ]\n"), 0o700))
	t.Setenv("PATH", binDir)
	t.Setenv("MARKER", marker)
	t.Setenv("PROJECT_DIR", dir)
	t.Chdir(callerDir)

	env := newManifestEnv()
	res, err := env.buildManifestIn(t, dir, "--no-create-app", "--no-deploy")
	require.NoError(t, err)
	require.NoFileExists(t, marker)

	_, err = launchPlan(t, res)
	require.NoError(t, err)
	require.FileExists(t, marker)
	contents, err := os.ReadFile(marker)
	require.NoError(t, err)
	workingDirs := strings.Fields(string(contents))
	require.Len(t, workingDirs, 3)
	for _, workingDir := range workingDirs {
		require.Equal(t, dir, workingDir)
	}
}

func TestPhoenixSetupFailureHappensBeforeAppCreation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses an executable shell fixture")
	}

	dir := filepath.Join(t.TempDir(), "my-app")
	binDir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"mix.exs":  `{:phoenix, "~> 1.7.9"}`,
		"mix.lock": `%{"phoenix": {:hex, :phoenix, "1.7.18"}}`,
	})
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "mix"), []byte("#!/bin/sh\necho compile-failed >&2\nexit 7\n"), 0o700))
	t.Setenv("PATH", binDir)
	t.Chdir(dir)

	env := newManifestEnv()
	res, err := env.buildManifestIn(t, dir, "--no-deploy")
	require.NoError(t, err)

	_, err = launchPlan(t, res)
	require.ErrorContains(t, err, "failed running")
	require.Empty(t, env.created)
}

func TestPhoenixManifestResumeRestoresPreLaunchCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses an executable shell fixture")
	}

	dir := filepath.Join(t.TempDir(), "my-app")
	callerDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "commands")
	binDir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"mix.exs":  `{:phoenix, "~> 1.7.9"}`,
		"mix.lock": `%{"phoenix": {:hex, :phoenix, "1.7.18"}}`,
	})
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "mix"), []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$MARKER\"\n"), 0o700))
	t.Setenv("PATH", binDir)
	t.Setenv("MARKER", marker)
	t.Chdir(callerDir)

	env := newManifestEnv()
	res, err := env.buildManifestIn(t, dir, "--manifest", "--no-create-app", "--no-deploy")
	require.NoError(t, err)
	require.NoFileExists(t, marker)

	var buf bytes.Buffer
	require.NoError(t, json.NewEncoder(&buf).Encode(res.manifest))
	var loaded LaunchManifest
	require.NoError(t, json.Unmarshal(buf.Bytes(), &loaded))

	cache := &planBuildCache{
		appConfig:        loaded.Config,
		appNameValidated: true,
		warnedNoCcHa:     true,
	}
	state, err := stateFromManifest(res.ctx, loaded, cache, &recoverableErrorBuilder{})
	require.NoError(t, err)
	require.NotNil(t, state.sourceInfo)
	require.Equal(t, "Phoenix", state.sourceInfo.Family)
	require.NoError(t, state.satisfyScannerBeforeLaunch(res.ctx))

	commands, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Contains(t, string(commands), "phx.gen.release --docker")
}

func TestLaunchFlagsReachFlyToml(t *testing.T) {
	env := newManifestEnv()
	res, _, err := env.launchFrom(t, dockerfileApp,
		"--name", "chosen",
		"--region", "lhr",
		"--vm-memory", "512",
		"--internal-port", "9000",
		"--command", "nginx -g 'daemon off;'",
		"--volume", "data:/data",
		"--env", "FOO=bar",
	)
	require.NoError(t, err)

	require.Len(t, env.created, 1)
	assert.Equal(t, "chosen", env.created[0].Name)

	cfg := loadFlyToml(t, res.dir)
	assert.Equal(t, "chosen", cfg.AppName)
	assert.Equal(t, "lhr", cfg.PrimaryRegion)
	require.NotNil(t, cfg.HTTPService)
	assert.Equal(t, 9000, cfg.HTTPService.InternalPort, "--internal-port beats EXPOSE")
	assert.Equal(t, "nginx -g 'daemon off;'", cfg.Processes["app"])
	require.Len(t, cfg.Mounts, 1)
	assert.Equal(t, "data", cfg.Mounts[0].Source)
	assert.Equal(t, "/data", cfg.Mounts[0].Destination)
	assert.Equal(t, "bar", cfg.Env["FOO"])
	require.Len(t, cfg.Compute, 1)
	assert.Equal(t, "512mb", cfg.Compute[0].Memory)

	// A Dockerfile app keeps the user's Dockerfile.
	dockerfile, err := os.ReadFile(filepath.Join(res.dir, "Dockerfile"))
	require.NoError(t, err)
	assert.Equal(t, dockerfileApp["Dockerfile"], string(dockerfile))
}

func TestLaunchAutoStop(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		args       []string
		memoryMB   int
		want       fly.MachineAutostop
	}{
		{"large preset", "suspend", []string{"--vm-size", "performance-2x"}, 4096, fly.MachineAutostopStop},
		{"memory override", "suspend", []string{"--vm-size", "shared-cpu-2x", "--vm-memory", "4096"}, 4096, fly.MachineAutostopStop},
		{"2GB preset", "suspend", []string{"--vm-size", "performance-1x"}, 2048, fly.MachineAutostopSuspend},
		{"2GB explicit", "suspend", []string{"--vm-memory", "2048"}, 2048, fly.MachineAutostopSuspend},
		{"off", "off", []string{"--vm-size", "performance-2x"}, 4096, fly.MachineAutostopOff},
		{"stop", "stop", []string{"--vm-size", "shared-cpu-1x"}, 256, fly.MachineAutostopStop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"--auto-stop", tc.mode}, tc.args...)
			res, _, err := newManifestEnv().launchFrom(t, goApp, args...)
			require.NoError(t, err)

			cfg := loadFlyToml(t, res.dir)
			machine, err := cfg.ToMachineConfig("app", nil)
			require.NoError(t, err)
			require.Equal(t, tc.memoryMB, machine.Guest.MemoryMB)
			require.NotNil(t, cfg.HTTPService)
			assert.Equal(t, new(tc.want), cfg.HTTPService.AutoStopMachines)
		})
	}
}

func TestLaunchRetiredRegionReplacements(t *testing.T) {
	for _, tc := range []struct {
		requested string
		rejected  string
		want      string
	}{
		{requested: "atl", rejected: "dfw", want: "iad"},
		{requested: "den", rejected: "dfw", want: "iad"},
		{requested: "mia", rejected: "dfw", want: "iad"},
		{requested: "gdl", rejected: "dfw", want: "iad"},
		{requested: "qro", rejected: "dfw", want: "iad"},
		{requested: "bos", rejected: "ewr", want: "iad"},
		{requested: "phx", rejected: "lax", want: "sjc"},
		{requested: "yul", rejected: "yyz", want: "iad"},
		{requested: "waw", rejected: "ams", want: "fra"},
		{requested: "mad", rejected: "cdg", want: "fra"},
		{requested: "bog", rejected: "gru", want: "sjc"},
		{requested: "gig", rejected: "gru", want: "sjc"},
		{requested: "scl", rejected: "gru", want: "sjc"},
		{requested: "eze", rejected: "gru", want: "sjc"},
		{requested: "cdg", want: "cdg"},
	} {
		t.Run(tc.requested, func(t *testing.T) {
			env := newManifestEnv()
			if tc.rejected != "" {
				env.rejectedRegions = []string{tc.rejected}
			}

			res, _, err := env.launchFrom(t, dockerfileApp, "--yes", "--region", tc.requested)
			require.NoError(t, err)
			require.Len(t, env.placements, 1)
			assert.Equal(t, tc.want, env.placements[0].Region)
			require.Len(t, env.created, 1)
			assert.Equal(t, "personal", env.created[0].Org)
			assert.Equal(t, tc.want, loadFlyToml(t, res.dir).PrimaryRegion)
		})
	}

	t.Run("direct region rejection", func(t *testing.T) {
		env := newManifestEnv()
		env.rejectedRegions = []string{"cdg"}
		_, err := env.buildManifestFrom(t, "my-app", dockerfileApp, "--no-deploy", "--yes", "--region", "cdg")

		require.ErrorContains(t, err, "region cdg specified on the command line: failed to get placements: invalid region")
		require.Len(t, env.placements, 1)
		assert.Equal(t, "cdg", env.placements[0].Region)
		assert.Empty(t, env.created)
	})
}

func TestLaunchNoCreateApp(t *testing.T) {
	env := newManifestEnv()
	res, out, err := env.launchFrom(t, dockerfileApp, "--no-create-app")
	require.NoError(t, err)

	assert.Empty(t, env.created, "no app created")
	assert.NotContains(t, out, "Created app")
	assert.Equal(t, "my-app", loadFlyToml(t, res.dir).AppName)
}

func TestLaunchConfigFormat(t *testing.T) {
	for _, tc := range []struct {
		flag string
		file string
	}{
		{flag: "--json", file: "fly.json"},
		{flag: "--yaml", file: "fly.yaml"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			res, _, err := newManifestEnv().launchFrom(t, dockerfileApp, tc.flag)
			require.NoError(t, err)

			assert.FileExists(t, filepath.Join(res.dir, tc.file))
			assert.NoFileExists(t, filepath.Join(res.dir, "fly.toml"))

			cfg, err := appconfig.LoadConfig(filepath.Join(res.dir, tc.file))
			require.NoError(t, err)
			assert.Equal(t, "my-app", cfg.AppName)
		})
	}
}

// Relaunching with --copy-config keeps what the user put in fly.toml that the
// plan doesn't know about.
func TestLaunchCopyConfigKeepsSettings(t *testing.T) {
	flyToml := `app = 'from-toml'
primary_region = 'syd'
kill_signal = 'SIGTERM'

[build]
  dockerfile = 'Dockerfile.old'
  ignorefile = '.customignore'
  build-target = 'runtime'
  compression = 'gzip'
  compression_level = 3

  [build.args]
    MODE = 'production'

[env]
  LOG_LEVEL = 'debug'

[http_service]
  internal_port = 4000
  auto_stop_machines = 'off'

[[vm]]
  memory = '2gb'
`
	env := newManifestEnv()
	files := map[string]string{"Dockerfile.new": "FROM nginx\n"}
	res, err := env.buildManifestWithFlyToml(t, files, flyToml, "--copy-config", "--no-deploy", "--dockerfile", "Dockerfile.new")
	require.NoError(t, err)

	_, err = launchPlan(t, res)
	require.NoError(t, err)

	require.Len(t, env.created, 1)
	assert.Equal(t, "from-toml", env.created[0].Name)

	cfg := loadFlyToml(t, res.dir)
	assert.Equal(t, "from-toml", cfg.AppName)
	assert.Equal(t, "syd", cfg.PrimaryRegion)
	assert.Equal(t, "SIGTERM", *cfg.KillSignal)
	require.NotNil(t, cfg.Build)
	assert.Equal(t, "Dockerfile.new", cfg.Build.Dockerfile)
	assert.Equal(t, ".customignore", cfg.Build.Ignorefile)
	assert.Equal(t, "runtime", cfg.Build.DockerBuildTarget)
	assert.Equal(t, "gzip", cfg.Build.Compression)
	require.NotNil(t, cfg.Build.CompressionLevel)
	assert.Equal(t, 3, *cfg.Build.CompressionLevel)
	assert.Equal(t, map[string]string{"MODE": "production"}, cfg.Build.Args)
	assert.Equal(t, "debug", cfg.Env["LOG_LEVEL"])
	require.NotNil(t, cfg.HTTPService)
	assert.Equal(t, 4000, cfg.HTTPService.InternalPort)
	require.NotNil(t, cfg.HTTPService.AutoStopMachines)
	assert.Equal(t, fly.MachineAutostopOff, *cfg.HTTPService.AutoStopMachines)
	require.Len(t, cfg.Compute, 1)
	assert.Equal(t, "2gb", cfg.Compute[0].Memory)
}

func TestLaunchDockerignoreFromGitignore(t *testing.T) {
	files := map[string]string{
		"Dockerfile": "FROM nginx\n",
		".gitignore": "node_modules\n.env\n",
	}

	t.Run("--dockerignore-from-gitignore", func(t *testing.T) {
		res, _, err := newManifestEnv().launchFrom(t, files, "--dockerignore-from-gitignore")
		require.NoError(t, err)

		dockerignore, err := os.ReadFile(filepath.Join(res.dir, ".dockerignore"))
		require.NoError(t, err)
		lines := strings.Split(string(dockerignore), "\n")
		assert.Contains(t, lines, "**/node_modules")
		assert.Contains(t, lines, "**/.env")
		// fly.toml and .git hold nothing the image needs.
		assert.Contains(t, lines, "fly.toml")
		assert.Contains(t, lines, ".git")
	})

	t.Run("headless without the flag", func(t *testing.T) {
		res, _, err := newManifestEnv().launchFrom(t, files)
		require.NoError(t, err)

		// The app brought its own Dockerfile, so launch leaves it alone.
		assert.NoFileExists(t, filepath.Join(res.dir, ".dockerignore"))
	})
}

func TestLaunchDockerignoreForGeneratedDockerfile(t *testing.T) {
	files := map[string]string{".gitignore": ".env\n"}
	for name, contents := range goApp {
		files[name] = contents
	}

	t.Run("--dockerignore-from-gitignore", func(t *testing.T) {
		res, _, err := newManifestEnv().launchFrom(t, files, "--dockerignore-from-gitignore")
		require.NoError(t, err)

		dockerignore, err := os.ReadFile(filepath.Join(res.dir, ".dockerignore"))
		require.NoError(t, err)
		lines := strings.Split(string(dockerignore), "\n")
		assert.Contains(t, lines, "**/.env")
		assert.Contains(t, lines, "fly.toml")
		assert.Contains(t, lines, ".git")
	})

	t.Run("headless without the flag", func(t *testing.T) {
		res, _, err := newManifestEnv().launchFrom(t, files)
		require.NoError(t, err)

		dockerignore, err := os.ReadFile(filepath.Join(res.dir, ".dockerignore"))
		require.NoError(t, err)
		assert.Equal(t, "fly.toml\n.git\n", string(dockerignore))
	})
}

func TestDjangoDockerignore(t *testing.T) {
	const custom = "private/\n"
	// Launch with --path from a different directory.
	t.Chdir(t.TempDir())
	project := func(t *testing.T) string {
		dir := filepath.Join(t.TempDir(), "my-app")
		writeFiles(t, dir, map[string]string{"requirements.txt": "Django\n"})
		return filepath.Join(dir, ".dockerignore")
	}
	launch := func(t *testing.T, ignore string, args ...string) error {
		t.Helper()
		res, err := newManifestEnv().buildManifestIn(t, filepath.Dir(ignore), append([]string{"--no-create-app", "--no-deploy"}, args...)...)
		require.NoError(t, err)
		require.Equal(t, "Django", res.cache.sourceInfo.Family)
		_, err = launchPlan(t, res)
		assert.NoFileExists(t, ".dockerignore")

		return err
	}

	t.Run("missing", func(t *testing.T) {
		ignore := project(t)
		require.NoError(t, launch(t, ignore))
		got, err := os.ReadFile(ignore)
		require.NoError(t, err)
		assert.Contains(t, string(got), "*.sqlite3")
	})
	t.Run("existing", func(t *testing.T) {
		ignore := project(t)
		require.NoError(t, os.WriteFile(ignore, []byte(custom), 0o600))
		require.NoError(t, launch(t, ignore))
		got, err := os.ReadFile(ignore)
		require.NoError(t, err)
		assert.Equal(t, custom, string(got))
	})
	t.Run("approved replacement", func(t *testing.T) {
		ignore := project(t)
		require.NoError(t, os.WriteFile(ignore, []byte(custom), 0o640))
		other := filepath.Join(t.TempDir(), "other")
		require.NoError(t, os.Link(ignore, other))
		require.NoError(t, launch(t, ignore, "--yes"))
		got, err := os.ReadFile(ignore)
		require.NoError(t, err)
		assert.Contains(t, string(got), "*.sqlite3")
		got, err = os.ReadFile(other)
		require.NoError(t, err)
		assert.Equal(t, custom, string(got))
		before, err := os.Stat(other)
		require.NoError(t, err)
		after, err := os.Stat(ignore)
		require.NoError(t, err)
		assert.Equal(t, before.Mode().Perm(), after.Mode().Perm())
	})
	t.Run("directory", func(t *testing.T) {
		ignore := project(t)
		require.NoError(t, os.Mkdir(ignore, 0o700))
		require.ErrorContains(t, launch(t, ignore), ".dockerignore")
		require.ErrorContains(t, launch(t, ignore, "--yes"), ".dockerignore")
		assert.DirExists(t, ignore)
	})
	for _, tc := range []struct {
		name     string
		existing bool
		args     []string
		wantErr  bool
	}{
		{"dangling symlink", false, nil, true},
		{"dangling symlink with --yes", false, []string{"--yes"}, true},
		{"keep symlink to existing file", true, nil, false},
		{"symlink to existing file with --yes", true, []string{"--yes"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ignore := project(t)
			target := filepath.Join(t.TempDir(), "target")
			if tc.existing {
				require.NoError(t, os.WriteFile(target, []byte(custom), 0o600))
			}
			if err := os.Symlink(target, ignore); err != nil {
				if runtime.GOOS == "windows" {
					t.Skipf("symlinks unavailable: %v", err)
				}
				t.Fatal(err)
			}
			err := launch(t, ignore, tc.args...)
			if tc.wantErr {
				assert.ErrorContains(t, err, ".dockerignore")
			} else {
				require.NoError(t, err)
			}
			link, err := os.Readlink(ignore)
			require.NoError(t, err)
			assert.Equal(t, target, link)
			if !tc.existing {
				_, err := os.Lstat(target)
				assert.ErrorIs(t, err, os.ErrNotExist)
				return
			}
			got, err := os.ReadFile(target)
			require.NoError(t, err)
			assert.Equal(t, custom, string(got))
		})
	}
}

func TestRequirementsInFallback(t *testing.T) {
	const api = "[project]\nname='example'\nrequires-python='>=3.12'\ndependencies=['fastapi[standard]']\n"
	const custom = "FROM python:3.12\nEXPOSE 8181\n"
	for _, tc := range []struct {
		name   string
		files  map[string]string
		family string
		port   int
	}{
		{"custom image", map[string]string{"Dockerfile": custom}, "Dockerfile", 8181},
		{"Go", map[string]string{"go.mod": "module example.com/app\n\ngo 1.22\n", "go.sum": "", "main.go": "package main\nfunc main() {}\n"}, "Go", 8080},
		{"FastAPI", map[string]string{"pyproject.toml": api}, "FastAPI", 8000},
		{"locked FastAPI", map[string]string{"pyproject.toml": api, "poetry.lock": ""}, "FastAPI", 8000},
		{"static site", map[string]string{"index.html": "<h1>Hello</h1>"}, "Static", 8080},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.files["requirements.in"] = "Django\npsycopg[binary]\nboto3\n"
			res, _, err := newManifestEnv().launchFrom(t, tc.files, "--yes", "--no-create-app")
			require.NoError(t, err)
			p := res.manifest.Plan
			assert.Equal(t, tc.family, p.ScannerFamily)
			assert.Equal(t, tc.port, p.HttpServicePort)
			assert.Nil(t, p.Postgres.Provider())
			assert.Nil(t, p.ObjectStorage.TigrisObjectStorage)
			assert.False(t, res.cache.sourceInfo.SkipDeploy)
			if tc.family == "Dockerfile" {
				dockerfile, err := os.ReadFile(filepath.Join(res.dir, "Dockerfile"))
				require.NoError(t, err)
				assert.Equal(t, custom, string(dockerfile))
			}
		})
	}
}

func TestLaunchPythonIncludes(t *testing.T) {
	for _, tc := range []struct {
		file, framework, family string
	}{
		{"requirements.in", "Django==5.2", "Django"},
		{"requirements.txt", "fastapi[standard]", "FastAPI"},
	} {
		t.Run(tc.family, func(t *testing.T) {
			files := map[string]string{
				tc.file:           "-r deps/base.in\n" + tc.framework + "\n",
				"deps/base.in":    "--requirement=storage.in\n-c pins.txt\n",
				"deps/storage.in": "boto3; sys_platform == 'linux'\nredis; sys_platform == 'win32'\n",
				"deps/pins.txt":   "psycopg==3.2\n",
			}
			res, _, err := newManifestEnv().launchFrom(t, files, "--yes", "--no-create-app")
			require.NoError(t, err)
			p := res.manifest.Plan
			assert.Equal(t, tc.family, p.ScannerFamily)
			assert.NotNil(t, p.ObjectStorage.TigrisObjectStorage)
			assert.Nil(t, p.Postgres.Provider())
			assert.Nil(t, p.Redis.Provider())
			dockerfile, err := os.ReadFile(filepath.Join(res.dir, "Dockerfile"))
			require.NoError(t, err)
			before, _, ok := strings.Cut(string(dockerfile), "pip install -r "+tc.file)
			require.True(t, ok, string(dockerfile))
			assert.Contains(t, before, "COPY . ")
		})
	}
}

func TestDjangoRequirementsIn(t *testing.T) {
	files := map[string]string{
		"requirements.in": "Django==5.2\ngunicorn\npsycopg[binary]\ndj-database-url\nboto3; sys_platform == 'win32'\n",
		"manage.py":       "",
		"demo/wsgi.py":    "",
	}
	res, err := newManifestEnv().buildManifestFrom(t, "my-app", files, "--yes")
	require.NoError(t, err)
	p := res.manifest.Plan
	assert.Equal(t, "Django", p.ScannerFamily)
	assert.Equal(t, 8000, p.HttpServicePort)
	assert.NotNil(t, p.Postgres.FlyPostgres)
	assert.Nil(t, p.ObjectStorage.TigrisObjectStorage)
	assert.False(t, res.cache.sourceInfo.SkipDeploy)

	res, _, err = newManifestEnv().launchFrom(t, files, "--yes", "--no-create-app")
	require.NoError(t, err)
	dockerfile, err := os.ReadFile(filepath.Join(res.dir, "Dockerfile"))
	require.NoError(t, err)
	assert.Contains(t, string(dockerfile), "COPY requirements.in /tmp/requirements.in")
	assert.Contains(t, string(dockerfile), "pip install -r /tmp/requirements.in")
	assert.Contains(t, string(dockerfile), "demo.wsgi")
	cfg := loadFlyToml(t, res.dir)
	require.NotNil(t, cfg.Deploy)
	assert.Equal(t, "python manage.py migrate --noinput", cfg.Deploy.ReleaseCommand)
}

func TestDjangoLaunchArtifacts(t *testing.T) {
	for _, tc := range []struct {
		name               string
		args               []string
		extra              map[string]string
		install, port      string
		pyproject          string
		omitPyproject      bool
		explicitDockerfile bool
	}{
		{name: "reported project", args: []string{"--yes", "--internal-port", "8080"}, extra: map[string]string{"uv.lock": "", "requirements.txt": "django"}, install: "pip install -r", port: "8080"},
		{name: "locked Poetry 2", args: []string{"--yes"}, extra: map[string]string{"poetry.lock": ""}, install: "poetry install", port: "8000"},
		{name: "legacy Poetry without lock", args: []string{"--yes"}, pyproject: "[tool.poetry]\nname = 'demo'\nversion = '0.1.0'\n[tool.poetry.dependencies]\npython = '^3.12'\ndjango = '^5.1'\n", install: "poetry install --only main --no-root --no-interaction", port: "8000"},
		{name: "plain project metadata", args: []string{"--yes"}, install: "uv pip install --system --no-cache -r pyproject.toml", port: "8000"},
		{name: "PEP 621 with uv lock", args: []string{"--yes"}, extra: map[string]string{"uv.lock": ""}, install: "uv sync --frozen --no-install-project --no-dev", port: "8000"},
		{name: "requirements.in does not override a locked project", args: []string{"--yes"}, extra: map[string]string{"uv.lock": "", "requirements.in": "django\n"}, install: "uv sync --frozen --no-install-project --no-dev", port: "8000"},
		{name: "PEP 621 with Poetry settings and uv lock", args: []string{"--yes"}, pyproject: "[project] # package metadata\nname = 'demo'\ndependencies = ['django']\n[tool.poetry]\npackage-mode = false\n", extra: map[string]string{"uv.lock": ""}, install: "uv sync --frozen --no-install-project --no-dev", port: "8000"},
		{name: "unlocked Pipfile does not mask project metadata", args: []string{"--yes"}, extra: map[string]string{"Pipfile": "[packages]\nrequests = '*'\n"}, install: "uv pip install --system --no-cache -r pyproject.toml", port: "8000"},
		{name: "locked Pipfile does not mask project metadata", args: []string{"--yes"}, extra: map[string]string{"Pipfile": "[packages]\nrequests = '*'\n", "Pipfile.lock": "{}"}, install: "uv pip install --system --no-cache -r pyproject.toml", port: "8000"},
		{name: "unrelated requirements do not mask project metadata", args: []string{"--yes"}, extra: map[string]string{"requirements.txt": "requests\n"}, install: "uv pip install --system --no-cache -r pyproject.toml", port: "8000"},
		{name: "unlocked Pipfile", args: []string{"--yes"}, extra: map[string]string{"Pipfile": "[packages]\ndjango = '*'\n"}, install: "pipenv install --system --skip-lock", port: "8000", omitPyproject: true},
		{name: "locked Pipfile", args: []string{"--yes"}, extra: map[string]string{"Pipfile": "[packages]\ndjango = '*'\n", "Pipfile.lock": "{}"}, install: "pipenv install --deploy --system", port: "8000", omitPyproject: true},
		{name: "explicit Dockerfile", args: []string{"--yes", "--dockerfile", "Dockerfile"}, explicitDockerfile: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"Dockerfile": "FROM custom\nEXPOSE 9000\n", ".dockerignore": "private/\n"}
			if !tc.omitPyproject {
				files["pyproject.toml"] = tc.pyproject
				if tc.pyproject == "" {
					files["pyproject.toml"] = "[project]\nname = 'demo'\ndependencies = ['django']\n"
				}
			}
			for name, content := range tc.extra {
				files[name] = content
			}
			res, _, err := newManifestEnv().launchFrom(t, files, append(tc.args, "--no-create-app")...)
			require.NoError(t, err)
			cfg := loadFlyToml(t, res.dir)
			require.NotNil(t, cfg.HTTPService)
			dockerfile, err := os.ReadFile("Dockerfile")
			require.NoError(t, err)
			ignore, err := os.ReadFile(".dockerignore")
			require.NoError(t, err)
			if tc.explicitDockerfile {
				assert.Equal(t, "Dockerfile", res.cache.sourceInfo.Family)
				assert.Equal(t, files["Dockerfile"], string(dockerfile))
				assert.Equal(t, files[".dockerignore"], string(ignore))
				return
			}
			assert.Equal(t, "Django", res.cache.sourceInfo.Family)
			assert.Contains(t, string(ignore), "*.sqlite3")
			assert.Contains(t, string(dockerfile), tc.install)
			if tc.install != "poetry install" {
				assert.NotContains(t, string(dockerfile), "poetry.lock")
			}
			if tc.name == "PEP 621 with uv lock" {
				assert.Contains(t, string(dockerfile), "COPY pyproject.toml uv.lock /code/")
				assert.Contains(t, string(dockerfile), `ENV PATH="/code/.venv/bin:$PATH"`)
			}
			assert.NotContains(t, string(dockerfile), "pip install .")
			assert.Equal(t, tc.port, strconv.Itoa(cfg.HTTPService.InternalPort))
			assert.Equal(t, tc.port, cfg.Env["PORT"])
			assert.Contains(t, string(dockerfile), "EXPOSE "+tc.port)
			assert.Contains(t, string(dockerfile), "0.0.0.0:"+tc.port)
		})
	}
}

func TestDjangoStaticRoot(t *testing.T) {
	const base = "from pathlib import Path\nBASE_DIR = Path(__file__).resolve().parent.parent\nSTATIC_URL = 'static/'\n"
	const legacy = "import os\nBASE_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))\n"
	const root = "STATIC_ROOT = BASE_DIR / \"staticfiles\"\n"
	for _, tc := range []struct {
		name, settings, guestPath string
		collect                   bool
	}{
		{"staticfiles", base + root, "/code/staticfiles", true},
		{"static", base + "STATIC_ROOT = BASE_DIR / 'static' # assets", "/code/static", true},
		{"joined", base + "STATIC_ROOT = os.path.join(BASE_DIR, 'static')", "/code/static", true},
		{"legacy", legacy + "STATIC_ROOT = os.path.join(BASE_DIR, 'static')", "/code/static", true},
		{"string", base + "STATIC_ROOT = str(BASE_DIR / 'staticfiles')", "/code/staticfiles", true},
		{"nested", base + "STATIC_ROOT = BASE_DIR / 'public/assets/'", "/code/public/assets", true},
		{"missing", base, "", false},
		{"commented out", base + "# " + root, "", false},
		{"example", base + "'''\n" + root + "'''", "", false},
		{"dynamic", base + "STATIC_ROOT = os.getenv('ROOT')", "", true},
		{"unknown base", "BASE_DIR = get_base()\n" + root, "", true},
		{"override", base + root + "if DEBUG:\n    STATIC_ROOT = other", "", true},
		{"expression", base + "STATIC_ROOT = BASE_DIR / 'static' / tenant", "", true},
		{"absolute", base + "STATIC_ROOT = BASE_DIR / '/etc'", "", true},
		{"parent", base + "STATIC_ROOT = BASE_DIR / '../private'", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"requirements.txt": "Django\n", "demo/settings.py": tc.settings}
			res, out, err := newManifestEnv().launchFrom(t, files, "--no-create-app", "--no-db", "--yes")
			require.NoError(t, err)
			cfg := loadFlyToml(t, res.dir)
			assert.Equal(t, tc.collect && tc.guestPath == "", strings.Contains(out, "skipped [[statics]]"))
			if tc.guestPath == "" {
				assert.Empty(t, cfg.Statics)
			} else {
				assert.Equal(t, []appconfig.Static{{GuestPath: tc.guestPath, UrlPrefix: "/static/"}}, cfg.Statics)
			}
			dockerfile, err := os.ReadFile(filepath.Join(res.dir, "Dockerfile"))
			require.NoError(t, err)
			assert.NotContains(t, out, "generated SECRET_KEY")
			assert.NotContains(t, out, "django-insecure-build-only")
			assert.NotContains(t, string(dockerfile), "ENV SECRET_KEY")
			assert.Equal(t, tc.collect, strings.Contains(string(dockerfile), "RUN SECRET_KEY=django-insecure-build-only python manage.py collectstatic --noinput"))
			assert.Equal(t, tc.collect, strings.Contains(string(dockerfile), "python manage.py collectstatic --noinput"))
		})
	}

	for name, settings := range map[string][]string{
		"project root":      {"settings.py"},
		"multiple settings": {"demo/settings.py", "other/settings.py"},
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string]string{"requirements.txt": "Django\n"}
			for _, file := range settings {
				files[file] = base + root
			}
			res, _, err := newManifestEnv().launchFrom(t, files, "--no-create-app", "--yes")
			require.NoError(t, err)
			assert.Empty(t, loadFlyToml(t, res.dir).Statics)
		})
	}

	t.Run("existing statics", func(t *testing.T) {
		files := map[string]string{"requirements.txt": "Django\n", "demo/settings.py": base + root}
		const config = copyConfigBase + "\n[[statics]]\nguest_path = '/custom/public'\nurl_prefix = '/assets/'\n"
		res, err := newManifestEnv().buildManifestWithFlyToml(t, files, config, "--copy-config", "--no-create-app", "--no-deploy")
		require.NoError(t, err)
		original := loadFlyToml(t, res.dir)
		out, err := launchPlan(t, res)
		require.NoError(t, err)
		assert.NotContains(t, out, "skipped [[statics]]")
		assert.Equal(t, original.Statics, loadFlyToml(t, res.dir).Statics)
	})
}

func TestDjangoCollectStaticWithDefaultKey(t *testing.T) {
	files := map[string]string{
		"requirements.txt": "Django\n",
		"demo/settings.py": "STATIC_ROOT = '/code/static'\nSECRET_KEY = env('SECRET_KEY', default=get_random_secret_key())\n",
	}
	res, _, err := newManifestEnv().launchFrom(t, files, "--no-create-app", "--no-db", "--yes")
	require.NoError(t, err)
	dockerfile, err := os.ReadFile(filepath.Join(res.dir, "Dockerfile"))
	require.NoError(t, err)
	assert.Contains(t, string(dockerfile), "RUN python manage.py collectstatic --noinput")
	assert.NotContains(t, string(dockerfile), "SECRET_KEY")
}

func TestDjangoStaticRootWithPath(t *testing.T) {
	const settings = "from pathlib import Path\nBASE_DIR = Path(__file__).resolve().parent.parent\nSTATIC_ROOT = BASE_DIR / 'staticfiles'\n"
	for _, tc := range []struct{ file, guestPath string }{
		{"demo/settings.py", "/code/staticfiles"},
		{"demo/settings/production.py", "/code/demo/staticfiles"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			caller := t.TempDir()
			writeFiles(t, caller, map[string]string{"other/settings.py": "STATIC_ROOT = get_root()\n"})
			t.Chdir(caller)
			dir := filepath.Join(t.TempDir(), "my-app")
			writeFiles(t, dir, map[string]string{
				"requirements.txt":                          "Django\n",
				".venv/lib/site-packages/other/settings.py": settings,
				tc.file: settings,
			})

			res, err := newManifestEnv().buildManifestIn(t, dir, "--no-create-app", "--no-deploy", "--yes")
			require.NoError(t, err)
			_, err = launchPlan(t, res)
			require.NoError(t, err)
			assert.Equal(t, []appconfig.Static{{GuestPath: tc.guestPath, UrlPrefix: "/static/"}}, loadFlyToml(t, dir).Statics)
			dockerfile, err := os.ReadFile(filepath.Join(dir, "Dockerfile"))
			require.NoError(t, err)
			assert.Contains(t, string(dockerfile), "RUN SECRET_KEY=django-insecure-build-only python manage.py collectstatic --noinput")
		})
	}
}

func TestLaunchPythonBuildpackRequirements(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		files                map[string]string
		wantArg, wantCommand string
	}{
		{
			name:        "requirements.in only",
			files:       map[string]string{"requirements.in": "gunicorn==23.0.0\n"},
			wantArg:     "requirements.in",
			wantCommand: "gunicorn app:app",
		},
		{
			name:        "Windows-only gunicorn",
			files:       map[string]string{"requirements.in": "gunicorn; sys_platform == 'win32'\n", "app.py": ""},
			wantArg:     "requirements.in",
			wantCommand: "python app.py",
		},
		{
			name:        "requirements.txt takes precedence",
			files:       map[string]string{"requirements.txt": "requests\n", "requirements.in": "gunicorn\n", "main.py": ""},
			wantCommand: "python main.py",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, _, err := newManifestEnv().launchFrom(t, tc.files, "--yes", "--no-create-app")
			require.NoError(t, err)
			require.Equal(t, "Python", res.manifest.Plan.ScannerFamily)
			assert.True(t, res.cache.sourceInfo.SkipDeploy)
			cfg := loadFlyToml(t, res.dir)
			require.NotNil(t, cfg.Build)
			assert.Equal(t, "paketobuildpacks/builder:base", cfg.Build.Builder)
			assert.Equal(t, tc.wantArg, cfg.Build.Args["BP_PIP_REQUIREMENT"])
			procfile, err := os.ReadFile(filepath.Join(res.dir, "Procfile"))
			require.NoError(t, err)
			assert.Contains(t, string(procfile), "web: "+tc.wantCommand+"\n")
		})
	}
}

func TestLaunchDockerfileStages(t *testing.T) {
	const dockerfile = `FROM alpine AS base
expose 3210
FROM base AS web
FROM alpine AS worker
expose 9000
VOLUME /worker-data
`
	worker := []appconfig.Mount{{Source: "worker_data", Destination: "/worker-data"}}
	for _, tc := range []struct {
		name   string
		flags  []string
		target string
		port   int
		mounts []appconfig.Mount
	}{
		{"last stage", nil, "", 9000, worker},
		{"inherited", []string{"--build-target", "web"}, "web", 3210, nil},
		{"explicit Dockerfile", []string{"--dockerfile", "Dockerfile", "--build-target", "web"}, "web", 3210, nil},
		{"overrides", []string{"--internal-port", "5555", "--volume", "custom:/data"}, "", 5555, []appconfig.Mount{{Source: "custom", Destination: "/data"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, _, err := newManifestEnv().launchFrom(t, map[string]string{"Dockerfile": dockerfile}, append([]string{"--yes"}, tc.flags...)...)
			require.NoError(t, err)
			cfg := loadFlyToml(t, res.dir)
			assert.Equal(t, tc.target, cfg.DockerBuildTarget())
			assert.Equal(t, tc.port, cfg.InternalPort())
			assert.Equal(t, tc.mounts, cfg.Mounts)
		})
	}
}

func TestLaunchJSDockerfilePort(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is not installed")
	}
	const node = `{"scripts":{"start":"node server.js"}}`
	const meteor = `{"scripts":{"start":"meteor run"}}`
	for _, tc := range []struct {
		name, pkg, instructions, server string
		port                            int
	}{
		{"Meteor", meteor, "expose 4000", "", 3000},
		{"Meteor with an uppercase port", meteor, "EXPOSE 4000", "", 3000},
		{"selected stage", node, "expose 3210\nFROM node AS worker\nexpose 4000", "", 3210},
		{"source before fallback", node, "expose 4000", "const port = 5000", 5000},
		{"uppercase before source", node, "EXPOSE 4000", "const port = 5000", 4000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{
				"package.json": tc.pkg,
				"server.js":    tc.server,
				"Dockerfile":   "FROM node AS web\n" + tc.instructions + "\n",
			}
			res, _, err := newManifestEnv().launchFrom(t, files, "--yes", "--build-target", "web")
			require.NoError(t, err)
			cfg := loadFlyToml(t, res.dir)
			assert.Equal(t, "web", cfg.DockerBuildTarget())
			assert.Equal(t, tc.port, cfg.InternalPort())
			if tc.pkg == meteor {
				assert.Equal(t, "3000", cfg.Env["PORT"])
			} else {
				assert.Equal(t, "NodeJS", res.manifest.Plan.ScannerFamily)
			}
		})
	}
}

func TestLaunchJSDockerfileMounts(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is not installed")
	}
	files := map[string]string{
		"package.json": `{"scripts":{"start":"node server.js"}}`,
		"Dockerfile":   "FROM node AS base\nVOLUME /var/lib/my-data\nFROM base AS web\nFROM node AS worker\nVOLUME /worker\n",
	}
	// --path selects the app directory even if the parent has its own Dockerfile.
	parent := t.TempDir()
	t.Chdir(parent)
	writeFiles(t, parent, map[string]string{"package.json": files["package.json"], "Dockerfile": "FROM node AS web\nVOLUME /parent\n"})
	dir := filepath.Join(parent, "child")
	writeFiles(t, dir, files)
	res, err := newManifestEnv().buildManifestIn(t, dir, "--yes", "--no-deploy", "--build-target", "web")
	require.NoError(t, err)
	require.Equal(t, "NodeJS", res.manifest.Plan.ScannerFamily)
	_, err = launchPlan(t, res)
	require.NoError(t, err)
	assert.Equal(t, []appconfig.Mount{{Source: "my_data", Destination: "/var/lib/my-data"}}, loadFlyToml(t, res.dir).Mounts)

	// Even a plain VOLUME must not add a mount to a copied config.
	res, err = newManifestEnv().buildManifestWithFlyToml(t, files, copyConfigBase, "--copy-config", "--no-deploy")
	require.NoError(t, err)
	_, err = launchPlan(t, res)
	require.NoError(t, err)
	assert.Empty(t, loadFlyToml(t, res.dir).Mounts)
}

func TestLaunchDockerfileCopiedMount(t *testing.T) {
	const config = copyConfigBase + "[[mounts]]\nsource='data'\ndestination='/data'\ninitial_size='10gb'\n"
	files := map[string]string{"Dockerfile": "FROM alpine AS build\nVOLUME /data\nFROM alpine AS web\nVOLUME /temp\n"}
	res, err := newManifestEnv().buildManifestWithFlyToml(t, files, config, "--copy-config", "--no-deploy")
	require.NoError(t, err)
	_, err = launchPlan(t, res)
	require.NoError(t, err)
	assert.Equal(t, []appconfig.Mount{{Source: "data", Destination: "/data", InitialSize: "10gb"}}, loadFlyToml(t, res.dir).Mounts)
}

func TestLaunchDockerfileManifest(t *testing.T) {
	const service = "app = 'old-app'\n[http_service]\n  internal_port = 4000\n"
	const copied = service + "[[mounts]]\nsource='custom'\ndestination='/data'\ninitial_size='10gb'\n"
	const dockerfile = "FROM alpine AS web\nexpose 3000\nVOLUME /var/lib/my-data\n"
	const worker = "FROM alpine AS worker\nEXPOSE 9000\nVOLUME /worker\n"
	data := []appconfig.Mount{{Source: "my_data", Destination: "/var/lib/my-data"}}
	custom := []appconfig.Mount{{Source: "custom", Destination: "/data", InitialSize: "10gb"}}
	for _, tc := range []struct {
		name, config, extra string
		save, resume        []string
		target              string
		port                int
		mounts              []appconfig.Mount
	}{
		{"fresh", "", "", nil, nil, "", 3000, data},
		{"saved target", "", worker, []string{"--dockerfile", "Dockerfile", "--build-target", "web"}, nil, "web", 3000, data},
		{"new target", "", worker, nil, []string{"--build-target", "web"}, "web", 3000, data},
		{"overrides", "", worker, []string{"--internal-port", "5555", "--volume", "custom:/data"}, nil, "", 5555, []appconfig.Mount{{Source: "custom", Destination: "/data"}}},
		{"copied", copied, "", nil, nil, "", 4000, custom},
		{"copied to EXPOSE", copied, worker, []string{"--build-target", "web"}, []string{"--build-target", "worker"}, "worker", 9000, custom},
		{"restore copied port", copied, worker, []string{"--build-target", "worker"}, []string{"--build-target", "web"}, "web", 4000, custom},
		{"keep explicit port", copied, worker, []string{"--internal-port", "5555"}, []string{"--build-target", "web"}, "web", 5555, custom},
		{"copied without mounts", service + "[deploy]\nstrategy='canary'\n", "", nil, nil, "", 4000, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			writeFiles(t, dir, map[string]string{"Dockerfile": dockerfile + tc.extra})
			args := append([]string{"--manifest"}, tc.save...)
			if tc.config != "" {
				writeFiles(t, dir, map[string]string{"fly.toml": tc.config})
				args = append(args, "--copy-config")
			}
			env := newManifestEnv()
			manifest, _, err := env.launchWithConfig(t, dir, args...)
			require.NoError(t, err)
			writeFiles(t, dir, map[string]string{"plan.json": manifest})
			_, _, err = env.launchWithConfig(t, dir, append([]string{"--from-manifest", "plan.json"}, tc.resume...)...)
			require.NoError(t, err)
			cfg := loadFlyToml(t, dir)
			assert.Equal(t, tc.target, cfg.DockerBuildTarget())
			assert.Equal(t, tc.port, cfg.InternalPort())
			assert.Equal(t, tc.mounts, cfg.Mounts)
		})
	}
}

func TestLaunchDeferredBuildFlags(t *testing.T) {
	files := map[string]string{"Dockerfile": "FROM nginx AS web\nARG MODE\nFROM alpine AS worker\n"}
	for _, tc := range []struct {
		name   string
		flags  []string
		target string
	}{
		{"default", nil, ""},
		{"target", []string{"--build-target", "web"}, "web"},
		{"arg", []string{"--build-arg", "MODE=private-arg"}, ""},
		{"secret", []string{"--build-secret", "PRIVATE_KEY_ID=private-secret"}, ""},
		{"combined", []string{"--build-target", "web", "--build-arg", "MODE=private-arg", "--build-secret", "PRIVATE_KEY_ID=private-secret"}, "web"},
		{"explicit", []string{"--dockerfile", "Dockerfile", "--build-target", "web"}, "web"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := newManifestEnv().buildManifestFrom(t, "my-app", files, append([]string{"--yes", "--no-deploy"}, tc.flags...)...)
			require.NoError(t, err)
			out, stderr, err := launchPlanOutput(t, res)
			require.NoError(t, err)

			assert.Equal(t, tc.target, loadFlyToml(t, res.dir).DockerBuildTarget())
			data, err := os.ReadFile(filepath.Join(res.dir, "fly.toml"))
			require.NoError(t, err)
			artifacts := res.out + res.errOut + out + stderr + string(data)
			assert.NotContains(t, artifacts, "private-")
			assert.NotContains(t, artifacts, "PRIVATE_KEY_ID")
			if slices.Contains(tc.flags, "--build-arg") {
				assert.Contains(t, stderr, "--build-arg")
				assert.Contains(t, stderr, "fly deploy")
				assert.Contains(t, stderr, "[build.args]")
			} else {
				assert.NotContains(t, stderr, "--build-arg")
				assert.NotContains(t, stderr, "[build.args]")
			}
			if slices.Contains(tc.flags, "--build-secret") {
				assert.Contains(t, stderr, "Pass --build-secret again on `fly deploy`")
			} else {
				assert.NotContains(t, stderr, "--build-secret")
			}
		})
	}
}

func TestLaunchCopyBuildFlags(t *testing.T) {
	for _, target := range []string{"", "worker"} {
		t.Run("previous target="+target, func(t *testing.T) {
			config := "app = 'old-app'\n[build]\nbuild-target = '" + target + "'\n[build.args]\nMODE = 'original'\n"
			res, err := newManifestEnv().buildManifestWithFlyToml(t, dockerfileApp, config,
				"--copy-config", "--no-deploy", "--build-target", "web", "--build-arg", "MODE=override")
			require.NoError(t, err)
			_, err = launchPlan(t, res)
			require.NoError(t, err)

			cfg := loadFlyToml(t, res.dir)
			require.NotNil(t, cfg.Build)
			assert.Equal(t, "web", cfg.DockerBuildTarget())
			assert.Equal(t, "original", cfg.Build.Args["MODE"])
		})
	}
}

func TestLaunchBlankAppWarnsAboutBuildArgs(t *testing.T) {
	res, err := newManifestEnv().buildManifestFrom(t, "my-app", nil,
		"--yes", "--no-deploy", "--build-arg", "MODE=private-arg", "--build-secret", "PRIVATE_KEY_ID=private-secret")
	require.NoError(t, err)
	require.Nil(t, res.cache.sourceInfo)
	out, stderr, err := launchPlanOutput(t, res)
	require.NoError(t, err)

	assert.Contains(t, stderr, "--build-arg")
	assert.Contains(t, stderr, "[build.args]")
	assert.Contains(t, stderr, "--build-secret")
	data, err := os.ReadFile(filepath.Join(res.dir, "fly.toml"))
	require.NoError(t, err)
	assert.NotContains(t, res.out+res.errOut+out+stderr+string(data), "private-")
}

func TestLaunchFrameworkWithExistingDockerfile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses an executable shell fixture")
	}

	// The JavaScript scanner runs before the Dockerfile scanner.
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "node"), []byte("#!/bin/sh\necho v22.0.0\n"), 0o700))
	t.Setenv("PATH", bin)
	files := map[string]string{
		"package.json": `{"scripts":{"start":"node index.js","dev":"vite"}}`,
		"Dockerfile":   "FROM nginx AS web\nFROM alpine AS worker\n",
	}
	res, err := newManifestEnv().buildManifestWithFlyToml(t, files, "app = 'my-app'\n[build.args]\nMODE = 'original'\n",
		"--yes", "--copy-config", "--no-deploy", "--build-target", "web", "--build-arg", "MODE=override")
	require.NoError(t, err)
	require.Equal(t, "Vite", res.manifest.Plan.ScannerFamily)
	_, err = launchPlan(t, res)
	require.NoError(t, err)

	cfg := loadFlyToml(t, res.dir)
	assert.Equal(t, "web", cfg.DockerBuildTarget())
	require.NotNil(t, cfg.Build)
	assert.Equal(t, "original", cfg.Build.Args["MODE"])
}

func TestLaunchCopyBuildArgsWithScannerDefaults(t *testing.T) {
	for _, tc := range []struct{ name, config, want string }{
		{"scanner default", "", "1.22"},
		{"configured version", "GO_VERSION = '1.24'", "1.24"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := newManifestEnv().buildManifestWithFlyToml(t, goApp,
				"app = 'my-app'\n[build.args]\nMODE = 'original'\n"+tc.config,
				"--copy-config", "--no-deploy")
			require.NoError(t, err)
			_, err = launchPlan(t, res)
			require.NoError(t, err)

			cfg := loadFlyToml(t, res.dir)
			require.NotNil(t, cfg.Build)
			assert.Equal(t, map[string]string{"MODE": "original", "GO_VERSION": tc.want}, cfg.Build.Args)
		})
	}
}
