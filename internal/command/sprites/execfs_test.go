package sprites

import (
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/flyerr"
)

// newSprites2API returns a fake API with one Sprites 2 sprite, "dev", whose
// exec runs the stat, find, cat and sudo mkdir commands execReadFS and
// pushDir send against the sprite's fake files. It also returns the commands
// run, one string each.
func newSprites2API(t *testing.T) (*spritesAPI, *fakeSprite, func() []string) {
	t.Helper()

	api := newSpritesAPI(t)
	sp := api.addSprite("dev")
	sp.info["backend"] = "sprites_2"

	var ran []string

	api.exec = func(c *execConn) {
		args := c.query["cmd"]

		api.mu.Lock()
		ran = append(ran, strings.Join(args, " "))
		code := runFakeCommand(c, sp, args)
		api.mu.Unlock()

		c.exit(code)
	}

	commands := func() []string {
		api.mu.Lock()
		defer api.mu.Unlock()

		return append([]string(nil), ran...)
	}

	return api, sp, commands
}

// runFakeCommand answers one command the way the sprite would. Every command
// must run through "sudo -n", as Sprites 2 writes files as root.
func runFakeCommand(c *execConn, sp *fakeSprite, args []string) int {
	if len(args) < 3 || args[0] != "sudo" || args[1] != "-n" {
		c.stderr("not run through sudo -n\n")
		return 127
	}

	args = args[2:]

	abs := func(name string) string {
		if !path.IsAbs(name) {
			name = path.Join(remoteHome, name)
		}

		return path.Clean(name)
	}

	switch {
	case len(args) == 6 && args[0] == "stat" && args[2] == "-c":
		name := abs(args[5])

		if sp.dirs[name] {
			c.stdout("41ed 4096 1700000000\n")
			return 0
		}

		if f, ok := sp.files[name]; ok {
			perm, _ := strconv.ParseUint(f.mode, 8, 32)
			c.stdout(fmt.Sprintf("%x %d 1700000000\n", 0o100000|perm, len(f.data)))

			return 0
		}

		c.stderr(fmt.Sprintf("stat: cannot statx '%s': No such file or directory\n", args[5]))

		return 1
	case len(args) >= 2 && args[0] == "find":
		dir := abs(args[1])
		if !sp.dirs[dir] {
			c.stderr(fmt.Sprintf("find: '%s': No such file or directory\n", args[1]))
			return 1
		}

		var out []string

		for d := range sp.dirs {
			if d != dir && path.Dir(d) == dir {
				out = append(out, path.Base(d)+"\x00d\x00755\x004096\x001700000000.5\x00")
			}
		}

		for name, f := range sp.files {
			if path.Dir(name) != dir {
				continue
			}

			kind := "f"
			if sp.unreadable[name] {
				kind = "l"
			}

			out = append(out, fmt.Sprintf("%s\x00%s\x00%s\x00%d\x001700000000.5\x00", path.Base(name), kind, strings.TrimPrefix(f.mode, "0"), len(f.data)))
		}

		sort.Strings(out)
		c.stdout(strings.Join(out, ""))

		return 0
	case len(args) == 5 && args[0] == "sh" && args[2] == readScript:
		name := abs(args[4])

		if f, ok := sp.files[name]; ok && !sp.unreadable[name] {
			c.stdout(string(f.data))
			return 0
		}

		if sp.unreadable[name] || sp.dirs[name] {
			c.stderr(fmt.Sprintf("%s: not a regular file\n", args[4]))
			return 1
		}

		c.stderr(fmt.Sprintf("cat: %s: No such file or directory\n", args[4]))

		return 1
	case strings.Join(args, " ") == "xargs -0 -r mkdir -p --":
		for _, dir := range strings.Split(strings.TrimSuffix(c.readStdin(), "\x00"), "\x00") {
			sp.dirs[abs(dir)] = true
		}

		return 0
	default:
		c.stderr("unexpected command\n")
		return 127
	}
}

// fileAPIReads lists requests that used the file API's read side, which
// Sprites 2 doesn't have.
func fileAPIReads(api *spritesAPI) []string {
	var reads []string

	for _, req := range api.requested() {
		if strings.Contains(req, "/fs/") && !strings.HasPrefix(req, "PUT ") {
			reads = append(reads, req)
		}
	}

	return reads
}

func TestFilePullOnSprites2ReadsThroughExec(t *testing.T) {
	api, sp, _ := newSprites2API(t)
	sp.putFile("/home/sprite/app.conf", "port=1", "0640")
	sp.putFile("/home/sprite/dist/index.html", "<html>", "0644")
	sp.putFile("/home/sprite/dist/js/app.js", "js", "0644")

	local := t.TempDir()

	e := newEnv(t, newFilePull(), "--sprite", "dev", "app.conf", filepath.Join(local, "app.conf"))
	require.NoError(t, runFilePull(e.ctx, api.session()))

	data, err := os.ReadFile(filepath.Join(local, "app.conf"))
	require.NoError(t, err)
	assert.Equal(t, "port=1", string(data))

	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(local, "app.conf"))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o640), info.Mode().Perm(), "the remote permissions are kept")
	}

	e = newEnv(t, newFilePull(), "--sprite", "dev", "-r", "/home/sprite/dist", filepath.Join(local, "out"))
	require.NoError(t, runFilePull(e.ctx, api.session()))

	data, err = os.ReadFile(filepath.Join(local, "out", "js", "app.js"))
	require.NoError(t, err)
	assert.Equal(t, "js", string(data))

	assert.Empty(t, fileAPIReads(api))
}

func TestFilePullOnSprites2MissingFile(t *testing.T) {
	api, _, _ := newSprites2API(t)

	e := newEnv(t, newFilePull(), "--sprite", "dev", "/home/sprite/nope", filepath.Join(t.TempDir(), "x"))
	err := runFilePull(e.ctx, api.session())

	require.ErrorIs(t, err, os.ErrNotExist)
	assert.Contains(t, err.Error(), "/home/sprite/nope")
}

// An entry that can't be read, such as a symlink to a directory or a FIFO, is
// skipped rather than ending the copy, as with the file API.
func TestFilePullOnSprites2SkipsUnreadableEntries(t *testing.T) {
	api, sp, _ := newSprites2API(t)
	sp.putFile("/home/sprite/d/ok.txt", "ok", "0644")
	sp.putFile("/home/sprite/d/link", "", "0777")
	sp.unreadable["/home/sprite/d/link"] = true

	local := filepath.Join(t.TempDir(), "d")

	e := newEnv(t, newFilePull(), "--sprite", "dev", "-r", "/home/sprite/d", local)
	err := runFilePull(e.ctx, api.session())

	require.ErrorContains(t, err, "1 entries could not be copied")

	data, readErr := os.ReadFile(filepath.Join(local, "ok.txt"))
	require.NoError(t, readErr)
	assert.Equal(t, "ok", string(data))
	assert.Contains(t, e.out.String(), "skipping /home/sprite/d/link")
}

func TestFilePushOnSprites2ChecksDirectoryThroughExec(t *testing.T) {
	api, sp, _ := newSprites2API(t)
	src := localTree(t, map[string]string{"a.txt": "A"})

	e := newEnv(t, newFilePush(), "--sprite", "dev", filepath.Join(src, "a.txt"), "/home/sprite/a.txt")
	require.NoError(t, runFilePush(e.ctx, api.session()))
	assert.Equal(t, map[string]string{"/home/sprite/a.txt": "A"}, remoteFiles(sp))

	e = newEnv(t, newFilePush(), "--sprite", "dev", filepath.Join(src, "a.txt"), "/home/sprite/nope/a.txt")
	err := runFilePush(e.ctx, api.session())
	require.ErrorContains(t, err, "remote directory /home/sprite/nope does not exist")
	assert.Equal(t, "Pass --parents to create it.", flyerr.GetErrorSuggestion(err))

	assert.Empty(t, fileAPIReads(api))
}

func TestFilePushOnSprites2MakesEmptyDirectoriesWithSudo(t *testing.T) {
	api, sp, commands := newSprites2API(t)

	src := localTree(t, map[string]string{"a.txt": "A"})
	require.NoError(t, os.Mkdir(filepath.Join(src, "empty"), 0o755))

	e := newEnv(t, newFilePush(), "--sprite", "dev", "--parents", "-r", src, "/home/sprite/up")
	require.NoError(t, runFilePush(e.ctx, api.session()))

	assert.Contains(t, commands(), "sudo -n xargs -0 -r mkdir -p --")
	assert.True(t, sp.dirs["/home/sprite/up/empty"])
	assert.Equal(t, "A", remoteFiles(sp)["/home/sprite/up/a.txt"])
}

func TestFileEditOnSprites2ReadsThroughExec(t *testing.T) {
	api, sp, _ := newSprites2API(t)
	sp.putFile("/etc/app.conf", "old", "0600")

	e := newEnv(t, newFileEdit(), "--sprite", "dev", "/etc/app.conf")
	e.in.WriteString("new")
	require.NoError(t, runFileEdit(e.ctx, api.session()))

	assert.Equal(t, "new", remoteFiles(sp)["/etc/app.conf"])
	assert.Equal(t, "600", sp.files["/etc/app.conf"].mode)
	assert.Empty(t, fileAPIReads(api))
}

// A sprite the API doesn't say runs on Sprites 2 keeps the file API.
func TestFilePullKeepsFileAPIOffSprites2(t *testing.T) {
	for _, backend := range []any{"sprites_1", nil} {
		api, sp, commands := newSprites2API(t)
		sp.info["backend"] = backend
		sp.putFile("/home/sprite/a.txt", "A", "0644")

		e := newEnv(t, newFilePull(), "--sprite", "dev", "/home/sprite/a.txt", filepath.Join(t.TempDir(), "a.txt"))
		require.NoError(t, runFilePull(e.ctx, api.session()))

		assert.Empty(t, commands(), "backend %v", backend)
		assert.NotEmpty(t, fileAPIReads(api), "backend %v", backend)
	}
}

// Names are passed so that no command reads them as options or expressions,
// and find is given a trailing slash so it follows a symlinked directory.
func TestFilePullOnSprites2Operands(t *testing.T) {
	api, sp, commands := newSprites2API(t)
	sp.putFile("/home/sprite/-x.txt", "dash", "0644")
	sp.putFile("/home/sprite/!/a.txt", "bang", "0644")

	local := t.TempDir()

	e := newEnv(t, newFilePull(), "--sprite", "dev", "--", "-x.txt", filepath.Join(local, "x.txt"))
	require.NoError(t, runFilePull(e.ctx, api.session()))

	e = newEnv(t, newFilePull(), "--sprite", "dev", "-r", "/home/sprite/!", filepath.Join(local, "bang"))
	require.NoError(t, runFilePull(e.ctx, api.session()))

	data, err := os.ReadFile(filepath.Join(local, "bang", "a.txt"))
	require.NoError(t, err)
	assert.Equal(t, "bang", string(data))

	ran := commands()
	assert.Contains(t, ran, "sudo -n stat -L -c %f %s %Y -- ./-x.txt")
	assert.Contains(t, ran, "sudo -n sh -c "+readScript+" sh ./-x.txt")
	assert.Contains(t, ran, `sudo -n find /home/sprite/!/ -mindepth 1 -maxdepth 1 -printf %f\0%y\0%m\0%s\0%T@\0`)
}

// A failed backend lookup leaves the file API in use, so the command reports
// the file API's own error rather than one from the lookup.
func TestFilePullKeepsFileAPIWhenBackendLookupFails(t *testing.T) {
	api, sp, commands := newSprites2API(t)
	sp.putFile("/home/sprite/a.txt", "A", "0644")

	serve := api.Config.Handler
	api.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/sprites/dev" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		serve.ServeHTTP(w, r)
	})

	e := newEnv(t, newFilePull(), "--sprite", "dev", "/home/sprite/a.txt", filepath.Join(t.TempDir(), "a.txt"))
	require.NoError(t, runFilePull(e.ctx, api.session()))

	assert.Empty(t, commands())
	assert.NotEmpty(t, fileAPIReads(api))
}

func TestFilePullOnSprites2PermissionDenied(t *testing.T) {
	api, _, _ := newSprites2API(t)
	api.exec = func(c *execConn) {
		c.stderr("cat: /root/secret: Permission denied\n")
		c.exit(1)
	}

	_, err := (&execReadFS{ctx: t.Context(), sprite: api.session().Client.Sprite("dev")}).ReadFile("/root/secret")
	require.ErrorIs(t, err, os.ErrPermission)
}

func TestProxyRefusesSprites2(t *testing.T) {
	api, _, _ := newSprites2API(t)

	for _, tc := range []struct {
		args       []string
		suggestion string
	}{
		{[]string{"8080"}, "fly sprites services register"},
		{[]string{"-W", "localhost:5432"}, "fly sprites services register"},
		{[]string{"-W", ":22"}, "fly sprites proxy --ssh"},
	} {
		e := newEnv(t, newProxy(), append([]string{"--sprite", "dev"}, tc.args...)...)
		err := runProxy(e.ctx, api.session())

		require.ErrorContains(t, err, "proxy is not available for sprite dev, which runs on Sprites 2")
		assert.Contains(t, flyerr.GetErrorSuggestion(err), tc.suggestion)
	}

	for _, req := range api.requested() {
		assert.NotContains(t, req, "/proxy")
	}
}

func TestUnixMode(t *testing.T) {
	assert.Equal(t, os.ModeDir|0o755, unixMode(0o040755))
	assert.Equal(t, os.FileMode(0o644), unixMode(0o100644))
	assert.Equal(t, os.ModeNamedPipe|0o600, unixMode(0o010600))
}
