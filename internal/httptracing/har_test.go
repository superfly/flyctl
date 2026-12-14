package httptracing

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/haileys/go-harlog"
)

func TestFinishWritesValidHARWithNoRequests(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.har")
	t.Setenv("FLYCTL_OUTPUT_HAR", path)

	previous := har
	t.Cleanup(func() { har = previous })
	har = nil

	Init()
	if har == nil {
		t.Fatal("Init did not enable HAR tracing with FLYCTL_OUTPUT_HAR set")
	}

	Finish()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading HAR file: %v", err)
	}

	var doc struct {
		Log struct {
			Entries json.RawMessage `json:"entries"`
		} `json:"log"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("HAR file is not valid JSON: %v", err)
	}

	if got := string(doc.Log.Entries); got != "[]" {
		t.Fatalf("log.entries = %s, want []; a null entries array is rejected by HAR importers", got)
	}
}

func TestFinishReplacesPermissiveHARWithOwnerOnlyFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows file modes do not describe ACLs")
	}
	path := filepath.Join(t.TempDir(), "trace.har")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	setHARPath(t, path)

	Finish()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("HAR mode = %o, want 600", got)
	}
}

func TestFinishDoesNotFollowFinalSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privileges on Windows")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	path := filepath.Join(dir, "trace.har")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	setHARPath(t, path)

	Finish()

	if data, err := os.ReadFile(target); err != nil || string(data) != "keep" {
		t.Fatalf("symlink target changed: data=%q err=%v", data, err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatal("HAR path is still a symlink")
	}
}

func setHARPath(t *testing.T, path string) {
	t.Helper()
	previous := har
	t.Cleanup(func() { har = previous })
	har = &harOpt{Path: path, Container: harlog.NewHARContainer()}
}
