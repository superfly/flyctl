//go:build !windows

package mcp

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

func inspectorTempEnv(path string) []string {
	return []string{"TMPDIR=" + filepath.Dir(path)}
}

func validateInspectorProxyInfoPermissions(file *os.File, info fs.FileInfo) error {
	if info.Mode().Perm() != 0o600 {
		return fmt.Errorf("MCP Inspector proxy configuration %q has permissions %04o, want 0600", file.Name(), info.Mode().Perm())
	}

	return nil
}
