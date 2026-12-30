package apptemplate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flag/flagctx"
)

func TestLaunchPutsLocalFilesInline(t *testing.T) {
	text := "# it's \"\"\"quoted\"\"\"\n\tpath = 'C:\\dir'\n\n[a] ${HOME} é\n"
	dir := writeTemplate(t, "example", map[string]string{
		ConfigFile: goodConfig + `
[[files]]
  guest_path = "/etc/app.conf"
  local_path = "app.conf"
  processes = ["app"]

[[files]]
  guest_path = "/etc/token"
  secret_name = "TOKEN_FILE"
`,
		"app.conf": text,
	})
	tmpl, err := Load(dir)
	require.NoError(t, err)

	work := t.TempDir()
	require.NoError(t, CopyDir(dir, work))
	l := &launch{t: tmpl, app: "example-abcd", region: "iad", r: &runner{dir: work}}
	require.NoError(t, l.writeConfig(map[string]string{"URL": "https://example-abcd.fly.dev"}))

	require.NoError(t, os.Remove(filepath.Join(work, "app.conf")))
	cfg, err := appconfig.LoadConfig(filepath.Join(work, ConfigFile))
	require.NoError(t, err)
	assert.Equal(t, []appconfig.File{
		{GuestPath: "/etc/app.conf", RawValue: text, Processes: []string{"app"}},
		{GuestPath: "/etc/token", SecretName: "TOKEN_FILE"},
	}, cfg.Files)
}

func TestLaunchRefusesFlagsItIgnores(t *testing.T) {
	flags := pflag.NewFlagSet("launch", pflag.ContinueOnError)
	for _, name := range []string{"template", "name", "image", "path"} {
		flags.String(name, "", "")
	}
	flags.Bool("no-deploy", false, "")
	ctx := flagctx.NewContext(context.Background(), flags)

	require.NoError(t, flags.Parse([]string{"--template", "example", "--name", "example-abcd"}))
	require.NoError(t, checkFlags(ctx))

	require.NoError(t, flags.Parse([]string{"--no-deploy", "--image", "nginx"}))
	assert.EqualError(t, checkFlags(ctx), "--image, --no-deploy can't be used with --template")
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestDownload(t *testing.T) {
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	for name, body := range map[string]string{
		"templates-main/README.md":               "repo",
		"templates-main/example/fly.toml":        "config",
		"templates-main/example/sprite/setup.sh": "setup",
		"templates-main/example-two/fly.toml":    "other",
		"templates-main/unsafe/../../outside":    "outside",
	} {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}))
		_, err := tw.Write([]byte(body))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())

	t.Setenv("GITHUB_TOKEN", "token")
	t.Setenv("FLY_TEMPLATES_REPO", "")
	t.Setenv("FLY_TEMPLATES_REF", "")
	status := http.StatusOK
	saved := http.DefaultClient.Transport
	t.Cleanup(func() { http.DefaultClient.Transport = saved })
	http.DefaultClient.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		assert.Equal(t, "https://github.com/superfly/templates/archive/main.tar.gz", req.URL.String())
		assert.Empty(t, req.Header.Get("Authorization"))

		return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(bytes.NewReader(archive.Bytes()))}, nil
	})

	dir := t.TempDir()
	got, err := Download(context.Background(), "example", dir)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, "example"), got)
	setup, err := os.ReadFile(filepath.Join(got, "sprite", "setup.sh"))
	require.NoError(t, err)
	assert.Equal(t, "setup", string(setup))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1)

	_, err = Download(context.Background(), "missing", t.TempDir())
	assert.EqualError(t, err, `superfly/templates@main has no template "missing"`)
	_, err = Download(context.Background(), "unsafe", t.TempDir())
	assert.ErrorContains(t, err, "unsafe path")
	status = http.StatusNotFound
	_, err = Download(context.Background(), "example", t.TempDir())
	assert.ErrorContains(t, err, "GitHub answered Not Found")
}
