package scanner

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/command/launch/plan"
	"github.com/superfly/flyctl/internal/flyerr"
)

func TestJsFrameworkUsesPackageManagerGeneratorCommand(t *testing.T) {
	originalPackage := packageJson
	t.Cleanup(func() { packageJson = originalPackage })

	for _, tc := range []struct {
		name      string
		command   string
		generator string
		files     []string
	}{
		{name: "npm uses scoped package", command: "npx", generator: "@flydotio/dockerfile@0.7.14"},
		{name: "bun keeps executable name", command: "bunx", generator: "dockerfile", files: []string{"bun.lockb"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			require.NoError(t, os.MkdirAll("node_modules/@flydotio/dockerfile", 0o755))
			require.NoError(t, os.WriteFile("node_modules/@flydotio/dockerfile/package.json", []byte(`{"version":"0.7.14"}`), 0o644))
			for _, name := range tc.files {
				require.NoError(t, os.WriteFile(name, nil, 0o644))
			}

			packageJson = map[string]any{
				"devDependencies": map[string]any{"@flydotio/dockerfile": "0.7.14"},
			}

			binDir := t.TempDir()
			command := tc.command
			script := `#!/bin/sh
printf '%s\n' "$*" > generator-args.txt
printf 'FROM scratch\n' > Dockerfile
`
			if runtime.GOOS == "windows" {
				command += ".cmd"
				script = `@echo off
>generator-args.txt echo %*
>Dockerfile echo FROM scratch
exit /b 0
`
			}
			require.NoError(t, os.WriteFile(filepath.Join(binDir, command), []byte(script), 0o755))
			t.Setenv("PATH", binDir)

			info := &SourceInfo{NonInteractive: true, Runtime: plan.RuntimeStruct{Language: "node", Version: "18.0.0"}}
			if tc.command == "bunx" {
				info.Runtime.Language = "bun"
			}
			err := JsFrameworkCallback("node-app", info, &plan.LaunchPlan{}, []string{"--port=8080"})
			require.NoError(t, err)
			args, err := os.ReadFile("generator-args.txt")
			require.NoError(t, err)
			require.Equal(t, tc.generator+" --port=8080", strings.TrimSpace(string(args)))

			dockerfile, err := os.ReadFile("Dockerfile")
			require.NoError(t, err)
			require.Equal(t, "FROM scratch", strings.TrimSpace(string(dockerfile)))
		})
	}
}

func TestNodeGeneratorPreflight(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses shell fixtures")
	}
	originalPackage := packageJson
	t.Cleanup(func() { packageJson = originalPackage })

	for _, tc := range []struct {
		name                                         string
		node                                         string
		declared, installedAt                        string
		modules, dockerfile, postgres, lookupFailure bool
		wantError                                    string
		wantCalls                                    string
	}{
		{name: "direct unsupported", node: "18.0.0", wantError: "requires a different Node.js version", wantCalls: "view\n"},
		{name: "install unsupported", modules: true, node: "20.8.9", wantError: "requires a different Node.js version", wantCalls: "view\n"},
		{name: "run checked version even if npm omits dev dependencies", modules: true, node: "20.9.0", wantCalls: "view\ninstall --save-dev @flydotio/dockerfile@2.0.0\nrun @flydotio/dockerfile@2.0.0\n"},
		{name: "direct compatible", node: "22.0.0", wantCalls: "view\nrun --yes @flydotio/dockerfile@2.0.0\n"},
		{name: "local generator incompatible", modules: true, declared: "^1.0.0", installedAt: ".", node: "20.9.0", wantError: "requires a different Node.js version"},
		{name: "local generator compatible", modules: true, declared: "^1.0.0", installedAt: ".", node: "18.0.0", wantCalls: "run @flydotio/dockerfile@1.0.0\n"},
		{name: "hoisted generator", declared: "^1.0.0", installedAt: "..", node: "18.0.0", wantCalls: "run --yes @flydotio/dockerfile@1.0.0\n"},
		{name: "hoisted generator conflicts with pin", declared: "2.0.0", installedAt: "..", node: "18.0.0", wantError: "install your project's dependencies"},
		{name: "stale local generator", modules: true, declared: "^2.0.0", installedAt: ".", node: "18.0.0", wantError: "install your project's dependencies"},
		{name: "local file dependency", modules: true, declared: "file:vendor/generator", installedAt: ".", node: "18.0.0", wantCalls: "run @flydotio/dockerfile@1.0.0\n"},
		{name: "clean locked checkout", declared: "^1.0.0", node: "22.0.0", wantError: "install your project's dependencies"},
		{name: "missing locked generator", modules: true, declared: "^1.0.0", node: "18.0.0", wantError: "install your project's dependencies"},
		{name: "missing exact pin", modules: true, declared: "1.0.0", node: "18.0.0", wantCalls: "view\nrun @flydotio/dockerfile@1.0.0\n"},
		{name: "failed metadata lookup", modules: true, lookupFailure: true, node: "22.0.0", wantError: "could not check", wantCalls: "view\n"},
		{name: "existing Dockerfile", modules: true, dockerfile: true, node: "18.0.0"},
		{name: "database still requires generation", dockerfile: true, postgres: true, node: "18.0.0", wantError: "requires a different Node.js version", wantCalls: "view\n"},
		{name: "database generation preserves skip", dockerfile: true, postgres: true, node: "22.0.0", wantCalls: "view\nrun --yes @flydotio/dockerfile@2.0.0 --skip\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.installedAt == ".." {
				dir = filepath.Join(dir, "workspace")
				require.NoError(t, os.Mkdir(dir, 0755))
			}
			t.Chdir(dir)
			write := func(path, contents string) {
				t.Helper()
				require.NoError(t, os.WriteFile(path, []byte(contents), 0755))
			}
			project := `{"scripts":{"start":"node app.js"}}`
			if tc.modules {
				require.NoError(t, os.Mkdir("node_modules", 0755))
			}
			if tc.declared != "" {
				project = `{"scripts":{"start":"node app.js"},"devDependencies":{"@flydotio/dockerfile":"` + tc.declared + `"}}`
			}
			if tc.installedAt != "" {
				generatorDir := filepath.Join(tc.installedAt, "node_modules/@flydotio/dockerfile")
				require.NoError(t, os.MkdirAll(generatorDir, 0755))
				write(filepath.Join(generatorDir, "package.json"), `{"version":"1.0.0","engines":{"node":"18.x"}}`)
			}
			write("package.json", project)
			lockfile := "{}"
			if tc.declared != "" && !strings.HasPrefix(tc.declared, "file:") {
				locked := strings.TrimPrefix(tc.declared, "^")
				lockfile = `{"lockfileVersion":3,"packages":{"node_modules/@flydotio/dockerfile":{"version":"` + locked + `"}}}`
			}
			write("package-lock.json", lockfile)
			if tc.lookupFailure {
				t.Setenv("FAIL_LOOKUP", "1")
			}
			if tc.dockerfile {
				write("Dockerfile", "FROM scratch\n")
			}
			bin := t.TempDir()
			write(filepath.Join(bin, "node"), "#!/bin/sh\necho v"+tc.node+"\n")
			write(filepath.Join(bin, "npm"), `#!/bin/sh
if [ "$1" = view ]; then
  echo view >> calls
  if [ "$FAIL_LOOKUP" = 1 ]; then exit 1; fi
  if [ "$2" = "@flydotio/dockerfile@1.0.0" ]; then
    echo '{"version":"1.0.0","engines":{"node":"18.x"}}'
    exit 0
  fi
  echo '{"version":"2.0.0","engines":{"node":"^20.9.0 || >=22"}}'
else
  echo "$*" >> calls
  echo changed > package-lock.json
fi`)
			write(filepath.Join(bin, "npx"), "#!/bin/sh\necho run \"$@\" >> calls\necho 'FROM scratch' > Dockerfile\n")
			t.Setenv("PATH", bin)
			info, err := configureJsFramework(dir, &ScannerConfig{})
			require.NoError(t, err)
			require.NotNil(t, info)
			if tc.postgres {
				info.DatabaseDesired = DatabaseKindPostgres
			}
			err = info.Callback("node-app", info, &plan.LaunchPlan{}, nil)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				if tc.wantError == "requires a different Node.js version" {
					require.Contains(t, flyerr.GetErrorSuggestion(err), "host Node.js")
					require.Contains(t, flyerr.GetErrorSuggestion(err), "Dockerfile")
				}
				lock, err := os.ReadFile("package-lock.json")
				require.NoError(t, err)
				require.Equal(t, lockfile, string(lock))
				manifest, err := os.ReadFile("package.json")
				require.NoError(t, err)
				require.Equal(t, project, string(manifest))
				if !tc.modules {
					require.NoDirExists(t, "node_modules")
				}
			} else {
				require.NoError(t, err)
			}
			calls, err := os.ReadFile("calls")
			if tc.wantCalls == "" {
				require.ErrorIs(t, err, os.ErrNotExist)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.wantCalls, string(calls))
			}
		})
	}
}

// Adding the generator to the project can fail on the project's own
// dependencies. The generator doesn't need to be installed there to run.
func TestNodeGeneratorFallsBackToNpx(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses shell fixtures")
	}
	originalPackage := packageJson
	t.Cleanup(func() { packageJson = originalPackage })

	const npm = `#!/bin/sh
if [ "$1" = view ]; then
  echo '{"version":"0.7.15","engines":{"node":">=16.0.0"}}'
  exit 0
fi
echo "$*" >> calls
echo 'npm error code EUNSUPPORTEDPROTOCOL' >&2
echo 'npm error Unsupported URL Type "workspace:": workspace:*' >&2
exit 1`

	for _, tc := range []struct {
		name, npx, wantError, wantCalls string
	}{
		{
			name:      "npx generates the Dockerfile",
			npx:       "#!/bin/sh\necho run \"$@\" >> calls\necho 'FROM scratch' > Dockerfile\n",
			wantCalls: "install --save-dev @flydotio/dockerfile@0.7.15\nrun --yes @flydotio/dockerfile@0.7.15 --port=8080\n",
		},
		{
			name:      "npx fails too",
			npx:       "#!/bin/sh\necho run \"$@\" >> calls\nexit 1\n",
			wantError: "workspace:*",
			wantCalls: "install --save-dev @flydotio/dockerfile@0.7.15\nrun --yes @flydotio/dockerfile@0.7.15 --port=8080\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			require.NoError(t, os.Mkdir("node_modules", 0o755))
			require.NoError(t, os.WriteFile("package.json", []byte(`{"scripts":{"start":"node app.js"},"dependencies":{"shared":"workspace:*"}}`), 0o644))
			bin := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(bin, "node"), []byte("#!/bin/sh\necho v22.0.0\n"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(bin, "npm"), []byte(npm), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(bin, "npx"), []byte(tc.npx), 0o755))
			t.Setenv("PATH", bin)

			info, err := configureJsFramework(".", &ScannerConfig{})
			require.NoError(t, err)
			require.NotNil(t, info)
			err = info.Callback("node-app", info, &plan.LaunchPlan{}, []string{"--port=8080"})
			if tc.wantError == "" {
				require.NoError(t, err)
				require.FileExists(t, "Dockerfile")
			} else {
				require.ErrorContains(t, err, "failed to install @flydotio/dockerfile")
				require.ErrorContains(t, err, tc.wantError)
			}
			calls, err := os.ReadFile("calls")
			require.NoError(t, err)
			require.Equal(t, tc.wantCalls, string(calls))
		})
	}
}

func TestNodeGeneratorRegistryCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses shell fixtures")
	}
	const manifest = `{"version":"2.0.0","engines":{"node":">=20"}}`
	for _, tc := range []struct{ name, manager, version, args, output string }{
		{"Yarn Classic", "yarn", "1.22.22", "info @flydotio/dockerfile --json", `{"type":"inspect","data":` + manifest + `}`},
		{"modern Yarn", "yarn", "4.9.2", "npm info @flydotio/dockerfile@latest --fields version,engines --json", manifest},
		{"pnpm", "pnpm", "", "view @flydotio/dockerfile@latest --json", manifest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			t.Setenv("COREPACK_ENABLE_AUTO_PIN", "1")
			cmd := "#!/bin/sh\n" +
				"[ \"$COREPACK_ENABLE_AUTO_PIN\" = 0 ] || exit 1\n" +
				"if [ \"$*\" = '--version' ]; then echo '" + tc.version + "'; exit 0; fi\n" +
				"[ \"$*\" = '" + tc.args + "' ] || exit 1\n" +
				"echo '" + tc.output + "'\n"
			require.NoError(t, os.WriteFile(filepath.Join(bin, tc.manager), []byte(cmd), 0755))
			t.Setenv("PATH", bin)
			_, err := checkNodeGenerator(tc.manager, "18.0.0", "")
			require.ErrorContains(t, err, "requires a different Node.js version")
			require.Contains(t, flyerr.GetErrorSuggestion(err), ">=20")
		})
	}
}

func TestNodeGeneratorNpmEngineRefusal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses shell fixtures")
	}
	originalPackage := packageJson
	t.Cleanup(func() { packageJson = originalPackage })

	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("node_modules", 0o755))
	require.NoError(t, os.WriteFile("package.json", []byte(`{"scripts":{"start":"node app.js"}}`), 0o644))
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "node"), []byte("#!/bin/sh\necho v23.11.0\n"), 0o755))
	const npm = `#!/bin/sh
if [ "$1" = view ]; then
  echo '{"version":"0.7.15","engines":{"node":">=16.0.0"}}'
  exit 0
fi
printf '%s\n' "$NPM_TEST_ERROR" >&2
exit 1`
	require.NoError(t, os.WriteFile(filepath.Join(bin, "npm"), []byte(npm), 0o755))
	t.Setenv("PATH", bin)

	// npm can omit the package ID and the code falls outside runGenerator's tail.
	const refusal = `npm error code EBADENGINE
npm error engine Unsupported engine
npm error engine Not compatible with your version of node/npm: undefined
npm error notsup Not compatible with your version of node/npm: undefined
npm error notsup Required: {"node":"^22.20.0 || >=24.5.0"}
npm error notsup Actual:   {"npm":"10.9.2","node":"v23.11.0"}
npm error A complete log of this run can be found in: /private/example`
	for _, tc := range []struct {
		name, stderr string
		wantAdvice   bool
	}{
		{"project", refusal, true},
		{"dependency", strings.ReplaceAll(refusal, "undefined", "dep@1.0.0"), true},
		{"npm version", strings.Replace(refusal, `{"node":`, `{"npm":`, 1), false},
		{"warning then unrelated failure", "npm warn EBADENGINE Unsupported engine\nnpm error code EACCES", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NPM_TEST_ERROR", tc.stderr)
			info, err := configureJsFramework(".", &ScannerConfig{})
			require.NoError(t, err)
			require.NotNil(t, info)
			err = info.Callback("node-app", info, &plan.LaunchPlan{}, nil)
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit)
			if tc.wantAdvice {
				require.ErrorContains(t, err, "npm rejected the host Node.js version")
				require.NotContains(t, err.Error(), "23.11.0")
				require.NotContains(t, err.Error(), "/private/example")
				require.NotContains(t, err.Error(), "^22.20.0")
				require.Contains(t, flyerr.GetErrorSuggestion(err), "^22.20.0 || >=24.5.0")
				require.Contains(t, flyerr.GetErrorSuggestion(err), "Dockerfile")
			} else {
				require.ErrorContains(t, err, "failed to install @flydotio/dockerfile")
				require.Empty(t, flyerr.GetErrorSuggestion(err))
			}
		})
	}
}
