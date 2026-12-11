package scanner

import (
	"fmt"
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
			script := fmt.Sprintf(`#!/bin/sh
if [ "$1" != "%s" ] || [ "$2" != "--port=8080" ]; then
  echo 'unexpected generator command' >&2
  exit 1
fi
printf 'FROM scratch\n' > Dockerfile
`, tc.generator)
			if runtime.GOOS == "windows" {
				command += ".cmd"
				script = fmt.Sprintf(`@echo off
if not "%%~1"=="%s" goto invalid
if not "%%~2"=="--port=8080" goto invalid
>Dockerfile echo FROM scratch
exit /b 0
:invalid
1>&2 echo unexpected generator command
exit /b 1
`, tc.generator)
			}
			require.NoError(t, os.WriteFile(filepath.Join(binDir, command), []byte(script), 0o755))
			t.Setenv("PATH", binDir)

			err := JsFrameworkCallback("node-app", &SourceInfo{NonInteractive: true}, &plan.LaunchPlan{}, []string{"--port=8080"})
			require.NoError(t, err)

			dockerfile, err := os.ReadFile("Dockerfile")
			require.NoError(t, err)
			require.Equal(t, "FROM scratch", strings.TrimSpace(string(dockerfile)))
		})
	}
}
