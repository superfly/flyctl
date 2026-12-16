package statics

import (
	"context"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/superfly/flyctl/internal/appconfig"
)

func TestOpenStaticFilesConfinesUploadsToRegularProjectFiles(t *testing.T) {
	project := t.TempDir()
	t.Chdir(project)
	if err := os.MkdirAll(filepath.Join("public", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("public", "index.html"), []byte("index"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("public", "nested", "app.js"), []byte("app"), 0o600); err != nil {
		t.Fatal(err)
	}

	root, files, err := openStaticFiles(t.Context(), "public")
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	slices.Sort(files)
	want := []string{"index.html", path.Join("nested", "app.js")}
	if !slices.Equal(files, want) {
		t.Fatalf("files = %q, want %q", files, want)
	}

	f, err := root.Open(files[0])
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	contents, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	if string(contents) != "index" {
		t.Fatalf("contents = %q, want index", contents)
	}
}

func TestPushValidatesAllStaticPathsBeforeTigrisChanges(t *testing.T) {
	project := t.TempDir()
	t.Chdir(project)
	if err := os.Mkdir("public", 0o755); err != nil {
		t.Fatal(err)
	}

	deployer := &DeployerState{
		appConfig: &appconfig.Config{},
		originalStatics: []appconfig.Static{
			{GuestPath: "public"},
			{GuestPath: "../"},
		},
	}
	if err := deployer.Push(context.Background()); err == nil {
		t.Fatal("Push accepted an escaping static path")
	}
}

func TestOpenStaticFilesRejectsProjectEscapesAndLinks(t *testing.T) {
	parent := t.TempDir()
	project := filepath.Join(parent, "project")
	if err := os.MkdirAll(filepath.Join(project, "public"), 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(parent, "secret")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(project)

	for _, path := range []string{"../", parent} {
		t.Run(path, func(t *testing.T) {
			root, _, err := openStaticFiles(t.Context(), path)
			if root != nil {
				_ = root.Close()
			}
			if err == nil {
				t.Fatalf("openStaticFiles(%q) succeeded", path)
			}
		})
	}

	if runtime.GOOS == "windows" {
		return
	}
	if err := os.Symlink(parent, "linked-root"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join("public", "linked-file")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join("real", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", "linked-parent"); err != nil {
		t.Fatal(err)
	}

	for _, candidate := range []string{"linked-root", "public", filepath.Join("linked-parent", "nested")} {
		t.Run(candidate, func(t *testing.T) {
			root, _, err := openStaticFiles(t.Context(), candidate)
			if root != nil {
				_ = root.Close()
			}
			if err == nil {
				t.Fatalf("openStaticFiles(%q) succeeded", candidate)
			}
		})
	}
}
