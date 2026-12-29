//go:build !windows

package statics

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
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

	root, _, err := openStaticFiles(t.Context(), "public")
	if root != nil {
		_ = root.Close()
	}
	if err == nil {
		t.Fatal("openStaticFiles accepted a non-regular entry")
	}
}

func TestPushChecksFileAccessBeforeUploading(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("first", 0700))
	require.NoError(t, os.WriteFile("first/index.html", []byte("abc"), 0600))
	require.NoError(t, os.Mkdir("second", 0700))
	require.NoError(t, os.WriteFile("second/private.txt", []byte("xyz"), 0000))
	if file, err := os.Open("second/private.txt"); err == nil {
		_ = file.Close()
		t.Skip("test user can read files without permission bits")
	}
	f, client := newFakeS3(t, map[string]string{})
	d := &DeployerState{
		app: &flaps.App{Name: "app"}, s3: client, bucket: "assets", appConfig: &appconfig.Config{},
		originalStatics: []appconfig.Static{{GuestPath: "first"}, {GuestPath: "second"}},
	}
	require.ErrorContains(t, d.Push(moveContext(t)), "second/private.txt")
	require.Empty(t, d.appConfig.Statics)
	require.Empty(t, f.keys())
}
