package scanner

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/command/launch/plan"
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
		{name: "npm uses scoped package", command: "npx", generator: "@flydotio/dockerfile"},
		{name: "bun keeps executable name", command: "bunx", generator: "dockerfile", files: []string{"bun.lockb"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			require.NoError(t, os.Mkdir("node_modules", 0o755))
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

			err := JsFrameworkCallback("node-app", &SourceInfo{NonInteractive: true}, &plan.LaunchPlan{}, []string{"--port=8080"})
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
