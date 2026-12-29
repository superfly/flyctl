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

	const npm12 = `[{"version":"2.0.0","engines":{"node":">=24"}}]`
	for _, tc := range []struct {
		name                                         string
		node                                         string
		npmView                                      string
		declared, installedAt                        string
		modules, dockerfile, postgres, lookupFailure bool
		wantError                                    string
		wantCalls                                    string
	}{
		{name: "direct unsupported", node: "18.0.0", wantError: "requires a different Node.js version", wantCalls: "view\n"},
		{name: "install unsupported", modules: true, node: "20.8.9", wantError: "requires a different Node.js version", wantCalls: "view\n"},
		{name: "run checked version even if npm omits dev dependencies", modules: true, node: "20.9.0", wantCalls: "view\ninstall --save-dev @flydotio/dockerfile@2.0.0\nrun @flydotio/dockerfile@2.0.0\n"},
		{name: "direct compatible", node: "22.0.0", wantCalls: "view\nrun --yes @flydotio/dockerfile@2.0.0\n"},
		{name: "npm 12 direct", node: "26.4.0", npmView: npm12, wantCalls: "view\nrun --yes @flydotio/dockerfile@2.0.0\n"},
		{name: "npm 12 install", modules: true, node: "26.4.0", npmView: npm12, wantCalls: "view\ninstall --save-dev @flydotio/dockerfile@2.0.0\nrun @flydotio/dockerfile@2.0.0\n"},
		{name: "npm 12 incompatible", modules: true, node: "22.23.1", npmView: npm12, wantError: "requires a different Node.js version", wantCalls: "view\n"},
		{name: "npm 12 wrong pin", declared: "1.0.0", node: "26.4.0", npmView: npm12, wantError: "does not match package.json", wantCalls: "view\n"},
		{name: "no results", node: "26.4.0", npmView: `[]`, wantError: "invalid @flydotio/dockerfile package metadata", wantCalls: "view\n"},
		{name: "multiple results", node: "26.4.0", npmView: `[{"version":"1.0.0"},{"version":"2.0.0"}]`, wantError: "invalid @flydotio/dockerfile package metadata", wantCalls: "view\n"},
		{name: "trailing JSON", node: "26.4.0", npmView: npm12 + " {}", wantError: "invalid @flydotio/dockerfile package metadata", wantCalls: "view\n"},
		{name: "invalid version", node: "26.4.0", npmView: `[{"version":"bad"}]`, wantError: "invalid @flydotio/dockerfile package version", wantCalls: "view\n"},
		{name: "invalid engine", node: "26.4.0", npmView: `[{"version":"2.0.0","engines":{"node":"???"}}]`, wantError: "invalid Node engine requirement", wantCalls: "view\n"},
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
			t.Setenv("NPM_VIEW", tc.npmView)
			write(filepath.Join(bin, "npm"), `#!/bin/sh
if [ "$1" = view ]; then
  echo view >> calls
  if [ "$FAIL_LOOKUP" = 1 ]; then exit 1; fi
  if [ -n "$NPM_VIEW" ]; then echo "$NPM_VIEW"; exit 0; fi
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

func TestNodeGeneratorPNPMWorkspace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses shell fixtures")
	}
	original := packageJson
	t.Cleanup(func() { packageJson = original })

	bin := t.TempDir()
	t.Setenv("PATH", bin)
	for _, tool := range []string{"node", "npm", "pnpm", "npx"} {
		const script = `#!/bin/sh
tool=${0##*/}
if [ "$tool" = node ]; then echo v22.0.0; exit 0; fi
echo "$tool $*" >> calls
case "$1" in
  view) echo '{"version":"2.0.0"}' ;;
  add) exit "${PNPM_TEST_ADD_STATUS:-0}" ;;
esac
if [ "$tool" = npx ]; then echo 'FROM scratch' > Dockerfile; fi
`
		require.NoError(t, os.WriteFile(filepath.Join(bin, tool), []byte(script), 0o755))
	}
	const (
		pnpm     = "pnpm view @flydotio/dockerfile@latest --json\npnpm add -D @flydotio/dockerfile@2.0.0\n"
		npm      = "npm view @flydotio/dockerfile@latest --json\nnpm install --save-dev @flydotio/dockerfile@2.0.0\n"
		run      = "npx @flydotio/dockerfile@2.0.0\n"
		direct   = "npm view @flydotio/dockerfile@latest --json\nnpx --yes @flydotio/dockerfile@2.0.0\n"
		declared = `"packageManager":"pnpm@10.0.0",`
		sibling  = `"dependencies":{"lib":"workspace:*"},`
		member   = declared + sibling
	)
	for _, tc := range []struct {
		name, fields, lock, want        string
		clean, workspaceAdvice, failAdd bool
	}{
		{name: "member with sibling", fields: member, want: pnpm + run, workspaceAdvice: true},
		{name: "clean member", fields: member, clean: true, want: direct, workspaceAdvice: true},
		{name: "local pnpm lock", fields: sibling, lock: "pnpm-lock.yaml", want: pnpm + run, workspaceAdvice: true},
		{name: "clean with local pnpm lock", fields: sibling, lock: "pnpm-lock.yaml", clean: true, want: direct, workspaceAdvice: true},
		{name: "member with pinned generator", fields: member + `"devDependencies":{"@flydotio/dockerfile":"2.0.0"},`, want: "npm view @flydotio/dockerfile@2.0.0 --json\n" + run, workspaceAdvice: true},
		{name: "self-contained member", fields: `"packageManager":"pnpm@10.0.0+sha512.abc",`, want: pnpm + run},
		{name: "self-contained with local pnpm lock", lock: "pnpm-lock.yaml", clean: true, want: direct},
		{name: "no declaration", fields: sibling, want: npm + run},
		{name: "invalid version", fields: `"packageManager":"pnpm@bad",`, want: npm + run},
		{name: "local npm lock", fields: member, lock: "package-lock.json", want: npm + run},
		{name: "npm shrinkwrap", fields: declared, lock: "npm-shrinkwrap.json", want: npm + run},
		{name: "workspace root", fields: member, lock: "pnpm-workspace.yaml", want: strings.Replace(pnpm, "add -D", "add -w -D", 1) + run, workspaceAdvice: true},
		{name: "pnpm refused install", fields: declared, want: pnpm, failAdd: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			write := func(path, value string) {
				require.NoError(t, os.WriteFile(path, []byte(value), 0o644))
			}
			write("pnpm-workspace.yaml", "packages: ['web']\n")
			write("pnpm-lock.yaml", "")
			require.NoError(t, os.Mkdir("web", 0o755))
			t.Chdir("web")
			if !tc.clean {
				require.NoError(t, os.Mkdir("node_modules", 0o755))
			}
			write("package.json", `{`+tc.fields+`"scripts":{"start":"node app.js"}}`)
			if tc.lock != "" {
				write(tc.lock, "")
			}
			if tc.failAdd {
				t.Setenv("PNPM_TEST_ADD_STATUS", "42")
			}

			info, err := configureJsFramework(".", &ScannerConfig{})
			require.NoError(t, err)
			require.NotNil(t, info)
			err = info.Callback("web", info, &plan.LaunchPlan{}, nil)
			if tc.failAdd {
				require.ErrorContains(t, err, "failed to install")
			} else {
				require.NoError(t, err)
			}
			calls, err := os.ReadFile("calls")
			require.NoError(t, err)
			require.Equal(t, tc.want, string(calls))
			require.False(t, info.SkipDeploy)
			require.Equal(t, tc.workspaceAdvice, strings.Contains(info.Notice, "workspace:"))
			require.Equal(t, tc.workspaceAdvice, info.DeployFromWorkspaceRoot)
			if tc.workspaceAdvice {
				require.Contains(t, info.DeployDocs, "workspace root")
			}
		})
	}
}
