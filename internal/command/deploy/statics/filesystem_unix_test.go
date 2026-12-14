//go:build !windows

package statics

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestOpenStaticFilesRejectsNonRegularEntries(t *testing.T) {
	project := t.TempDir()
	t.Chdir(project)
	if err := os.Mkdir("public", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join("public", "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}

	root, _, err := openStaticFiles("public")
	if root != nil {
		_ = root.Close()
	}
	if err == nil {
		t.Fatal("openStaticFiles accepted a non-regular entry")
	}
}
