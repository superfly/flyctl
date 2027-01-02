package apptemplate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/iostreams"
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
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "templates-main/example/key", Linkname: "/etc/passwd", Typeflag: tar.TypeSymlink}))
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "templates-main/example/hard", Linkname: "templates-main/README.md", Typeflag: tar.TypeLink}))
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
	assert.NoFileExists(t, filepath.Join(got, "key"))
	assert.NoFileExists(t, filepath.Join(got, "hard"))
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

func serveArchive(t *testing.T, files map[string]string) {
	t.Helper()
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: "templates-main/" + name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}))
		_, err := tw.Write([]byte(body))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())

	t.Setenv("FLY_TEMPLATES_REPO", "")
	t.Setenv("FLY_TEMPLATES_REF", "")
	saved := http.DefaultClient.Transport
	t.Cleanup(func() { http.DefaultClient.Transport = saved })
	http.DefaultClient.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(bytes.NewReader(archive.Bytes()))}, nil
	})
}

func TestDownloadCaps(t *testing.T) {
	serveArchive(t, map[string]string{"example/fly.toml": "config", "example/setup.sh": "setup", "other/big": "0123456789"})
	savedFile, savedTotal, savedFiles := maxFileBytes, maxTotalBytes, maxFiles
	t.Cleanup(func() { maxFileBytes, maxTotalBytes, maxFiles = savedFile, savedTotal, savedFiles })

	maxFileBytes = 8
	_, err := Download(context.Background(), "example", t.TempDir())
	require.NoError(t, err)

	cases := []struct {
		file, total int64
		files       int
		want        string
	}{
		{5, 100, 10, "in the archive is over"},
		{8, 10, 10, `the template "example" is over`},
		{8, 100, 1, `the template "example" has over 1 files`},
	}
	for _, tc := range cases {
		maxFileBytes, maxTotalBytes, maxFiles = tc.file, tc.total, tc.files
		_, err := Download(context.Background(), "example", t.TempDir())
		assert.ErrorContains(t, err, tc.want)
	}
}

func TestDownloadRefusesRedirectToHTTP(t *testing.T) {
	t.Setenv("FLY_TEMPLATES_REPO", "")
	t.Setenv("FLY_TEMPLATES_REF", "")
	saved := http.DefaultClient.Transport
	t.Cleanup(func() { http.DefaultClient.Transport = saved })
	http.DefaultClient.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		header := http.Header{"Location": {"http://codeload.github.com/superfly/templates/tar.gz/main"}}

		return &http.Response{StatusCode: http.StatusFound, Status: "302 Found", Header: header, Body: io.NopCloser(bytes.NewReader(nil)), Request: req}, nil
	})

	_, err := Download(context.Background(), "example", t.TempDir())
	assert.ErrorContains(t, err, "isn't https")
}

func TestLaunchChecksFlagsFirst(t *testing.T) {
	flags := pflag.NewFlagSet("launch", pflag.ContinueOnError)
	flags.String("image", "", "")
	flags.String("access-token", "", "")
	flags.Bool("auto-confirm", false, "")
	ctx := flagctx.NewContext(context.Background(), flags)

	require.NoError(t, flags.Parse([]string{"--image", "nginx"}))
	assert.EqualError(t, Launch(ctx, "example", noBillingCheck), "--image can't be used with --template")

	flags = pflag.NewFlagSet("launch", pflag.ContinueOnError)
	flags.String("access-token", "", "")
	flags.Bool("auto-confirm", false, "")
	ctx = flagctx.NewContext(context.Background(), flags)
	require.NoError(t, flags.Parse([]string{"--auto-confirm"}))
	require.NoError(t, checkFlags(ctx))
	require.NoError(t, flags.Parse([]string{"--access-token", "fo1_x"}))
	assert.ErrorContains(t, checkFlags(ctx), "--access-token can't be used with --template: the commands the launch runs use FLY_ACCESS_TOKEN or the saved login")
}

func recordFile(root string) string {
	return filepath.Join(root, "config", "template-launches", "example-abcd.json")
}

func TestSpriteLaunchRefusesAnExistingSprite(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "sprites"), []byte("example-abcd-2\nexample-abcd\n"), 0o600))

	printed, _, err := fakeLaunch(t, root, "sprite", "")
	assert.EqualError(t, err, "the Sprite example-abcd exists already: choose another name with --name")
	assert.NotContains(t, printed, "To remove what it made")
	args, readErr := os.ReadFile(filepath.Join(root, "args"))
	require.NoError(t, readErr)
	assert.Equal(t, "sprites list -o acme --prefix example-abcd --quiet\n", string(args))
	assert.NoFileExists(t, recordFile(root))
}

func TestSpriteLaunchRequiresSprites2WhenTheTemplateSaysSo(t *testing.T) {
	root := t.TempDir()
	_, _, err := fakeLaunch(t, root, "sprite", "")
	require.NoError(t, err)
	args, err := os.ReadFile(filepath.Join(root, "args"))
	require.NoError(t, err)
	assert.Contains(t, string(args), "sprites create example-abcd -o acme --skip-console\n")

	root = t.TempDir()
	spec := spriteSpec(keySpec()) + "\n[targets.sprite]\nwhy = \"For one person.\"\nsetup = \"sprite/setup.sh\"\nrequire_sprites_2 = true\n"
	_, _, err = fakeLaunchSpec(t, root, "sprite", "", spec, noBillingCheck)
	require.NoError(t, err)
	args, err = os.ReadFile(filepath.Join(root, "args"))
	require.NoError(t, err)
	assert.Contains(t, string(args), "sprites create example-abcd -o acme --skip-console --require-sprites-2\n")
}

func TestFailedSpriteCreateLeavesNoRecord(t *testing.T) {
	root := t.TempDir()
	printed, _, err := fakeLaunch(t, root, "sprite", "sprites create")
	assert.EqualError(t, err, "fly sprites create: exit status 1")
	assert.Contains(t, printed, "The launch stopped: fly sprites create: exit status 1")
	assert.NotContains(t, printed, "To remove what it made")
	assert.NoFileExists(t, recordFile(root))
}

func TestLaunchChecksBillingFirst(t *testing.T) {
	root := t.TempDir()
	refuse := func(_ context.Context, org *uiex.Organization, _ bool) error {
		return errors.New("organization " + org.Slug + " needs a payment method to launch apps")
	}

	_, _, err := fakeLaunchSpec(t, root, "machine", "", keySpec(), refuse)
	assert.EqualError(t, err, "organization acme needs a payment method to launch apps")
	assert.NoFileExists(t, filepath.Join(root, "args"))
	assert.NoFileExists(t, recordFile(root))
}

func TestLaunchHidesWhatServicesPrint(t *testing.T) {
	root := t.TempDir()
	spec := strings.Replace(goodSpec, "postgres = \"dev-256\"\n", "postgres = \"dev-256\"\nstorage = \"tigris\"\n", 1)

	printed, input, err := fakeLaunchSpec(t, root, "machine", "", spec, noBillingCheck)
	require.NoError(t, err)
	assert.Contains(t, input, `DATABASE_URL="""postgresql://fly-user:pgsecret123@direct.abc.flympg.net/fly-db"""`)
	args, readErr := os.ReadFile(filepath.Join(root, "args"))
	require.NoError(t, readErr)
	for _, secret := range []string{"pgsecret123", "tsec_secret123", "tid_key123"} {
		assert.NotContains(t, printed, secret)
		assert.NotContains(t, string(args), secret)
	}
	assert.Equal(t, int32(42), readRecord(t, recordFile(root)).AppID)
}

func TestSpriteLaunchRefusesSecretSteps(t *testing.T) {
	tmpl := &Template{
		Secrets: []Pair{{Name: "TOKEN"}},
		Steps:   []Step{{Title: "Sign in", Copy: "${inputs.ADMIN_PASSWORD}"}, {Title: "Copy your token", Copy: "${secrets.TOKEN}"}},
	}
	assert.EqualError(t, checkSpriteSteps(tmpl), "--target sprite: step 2 shows the secret TOKEN, and a Sprite gets no [secrets]")
	tmpl.Steps = tmpl.Steps[:1]
	assert.NoError(t, checkSpriteSteps(tmpl))
}

func launchToTarget(t *testing.T, ref string) (string, error) {
	t.Helper()
	flags := pflag.NewFlagSet("launch", pflag.ContinueOnError)
	flags.String("target", "", "")
	require.NoError(t, flags.Parse([]string{"--target", "nope"}))
	ios, _, _, errOut := iostreams.Test()
	ctx := flagctx.NewContext(iostreams.NewContext(context.Background(), ios), flags)
	err := Launch(ctx, ref, noBillingCheck)

	return errOut.String(), err
}

func TestLaunchPinsGalleryImagesOnly(t *testing.T) {
	unpinned := "[build]\n  image = \"example/app:1.0\"\n"
	warning := "warning: image example/app:1.0 isn't pinned by digest, so a new push to its tag changes what runs"
	stopped := `--target "nope": use machine or sprite`

	serveArchive(t, map[string]string{"example/" + TemplateFile: goodSpec, "example/" + ConfigFile: unpinned})
	for _, repo := range []string{"", "Superfly/Templates", "superfly/templates/"} {
		t.Setenv("FLY_TEMPLATES_REPO", repo)
		printed, err := launchToTarget(t, "example")
		assert.EqualError(t, err, "image example/app:1.0 isn't pinned by digest (@sha256:…), and every image in a template from superfly/templates must be", repo)
		assert.NotContains(t, printed, "ready to launch", repo)
	}

	t.Setenv("FLY_TEMPLATES_REPO", "someone/templates")
	printed, err := launchToTarget(t, "example")
	assert.EqualError(t, err, stopped)
	assert.Contains(t, printed, warning)

	printed, err = launchToTarget(t, writeTemplate(t, "example", map[string]string{ConfigFile: unpinned}))
	assert.EqualError(t, err, stopped)
	assert.Contains(t, printed, warning)
}
