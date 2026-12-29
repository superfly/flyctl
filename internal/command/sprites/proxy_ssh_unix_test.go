//go:build !windows

package sprites

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runShellScript runs sshShellScript with /bin/sh as the sprite would, with
// wrapper as its $1, home as HOME, and stdin as the session's input.
func runShellScript(t *testing.T, wrapper, home, stdin string) string {
	t.Helper()

	cmd := exec.Command("/bin/sh", "-c", sshShellScript, "sh", wrapper)
	cmd.Env = []string{"HOME=" + home, "SHELL=/bin/bash", "PATH=/usr/bin:/bin"}
	cmd.Stdin = strings.NewReader(stdin)

	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)

	return string(out)
}

func TestSSHShellScriptFallsBackToALoginShell(t *testing.T) {
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skip("needs /bin/bash")
	}

	home := t.TempDir()

	// Sprites 2: no console wrapper, so the user's login shell reads the
	// session, from home. This is how VS Code's Remote-SSH sends its script.
	out := runShellScript(t, filepath.Join(home, "missing-console"), home, "pwd; echo SHELL_OK; shopt -q login_shell && echo LOGIN\n")
	assert.Contains(t, out, home+"\nSHELL_OK\nLOGIN\n")
	assert.NotContains(t, out, "No such file")

	// Sprites 1: the wrapper is there and runs, through the login shell.
	wrapper := filepath.Join(home, "console")
	require.NoError(t, os.WriteFile(wrapper, []byte("#!/bin/sh\necho WRAPPER\n"), 0o755))

	assert.Equal(t, "WRAPPER\n", runShellScript(t, wrapper, home, ""))
}
