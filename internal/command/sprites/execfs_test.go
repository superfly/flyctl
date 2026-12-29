package sprites

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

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
	case len(args) == 9 && pushMode(args) == "join":
		stage, dest := abs(args[5]), abs(args[8])
		parts, _ := strconv.Atoi(args[6])
		first := sp.files[stage+".0"]

		for i := 1; i < parts; i++ {
			part := stage + "." + strconv.Itoa(i)
			first.data = append(first.data, sp.files[part].data...)
			delete(sp.files, part)
		}

		if sumOf(string(first.data)) != args[7] {
			c.stderr("the uploaded parts don't match the local file\n")
			return 1
		}

		if sp.dirs[dest] {
			c.stderr("mv: cannot overwrite directory with non-directory\n")
			return 1
		}

		delete(sp.files, stage+".0")
		delete(sp.files, stage+".probe")
		sp.files[dest] = first
		c.stdout("joined\n")

		return 0
	case len(args) == 6 && pushMode(args) == "clean":
		for name := range sp.files {
			if strings.HasPrefix(name, abs(args[5])+".") {
				delete(sp.files, name)
			}
		}

		return 0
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

// pushMode returns what a command asks pushScript to do, or "" if it doesn't
// run it.
func pushMode(args []string) string {
	if i := slices.Index(args, pushScript); i >= 0 && i+2 < len(args) {
		return args[i+2]
	}

	return ""
}

// sumOf is the SHA-256 sum of data, as sha256sum prints it.
func sumOf(data string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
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

// smallParts shrinks the file API's limit and the part size for a test.
func smallParts(t *testing.T) {
	t.Helper()

	oldMax, oldPart, oldDelay := maxFileWrite, filePartSize, fileWriteRetryDelay
	maxFileWrite, filePartSize, fileWriteRetryDelay = 16, 8, 0

	t.Cleanup(func() { maxFileWrite, filePartSize, fileWriteRetryDelay = oldMax, oldPart, oldDelay })
}

func TestFilePushOnSprites2SplitsLargeFiles(t *testing.T) {
	smallParts(t)

	tests := []struct {
		name   string
		data   string
		writes int
	}{
		{name: "at the limit", data: strings.Repeat("ab", 8), writes: 1},
		{name: "just over the limit", data: strings.Repeat("ab", 8) + "c", writes: 3},
		{name: "whole number of parts", data: "0123456789abcdefghijklmnopqrstuv", writes: 4},
		{name: "more parts than workers", data: strings.Repeat("0123456789", 20), writes: 25},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api, sp, _ := newSprites2API(t)
			src := filepath.Join(localTree(t, map[string]string{"big": tt.data}), "big")
			require.NoError(t, os.Chmod(src, 0o600))

			info, err := os.Stat(src)
			require.NoError(t, err)

			e := newEnv(t, newFilePush(), "--sprite", "dev", src, "big")
			require.NoError(t, runFilePush(e.ctx, api.session()))

			assert.Equal(t, map[string]string{"/home/sprite/big": tt.data}, remoteFiles(sp))
			assert.Equal(t, fmt.Sprintf("%o", info.Mode().Perm()), sp.files["/home/sprite/big"].mode)
			assert.Equal(t, tt.writes, api.fsWriteAttempts)
			assert.Equal(t, "big\n", e.out.String())
		})
	}
}

func TestFilePushOnSprites2SplitsLargeFilesInDirectories(t *testing.T) {
	smallParts(t)

	api, sp, _ := newSprites2API(t)
	big := strings.Repeat("0123456789", 5)
	src := localTree(t, map[string]string{"a.txt": "A", "sub/big": big})

	e := newEnv(t, newFilePush(), "--sprite", "dev", "--parents", "-r", src, "/srv/up")
	require.NoError(t, runFilePush(e.ctx, api.session()))

	assert.Equal(t, map[string]string{"/srv/up/a.txt": "A", "/srv/up/sub/big": big}, remoteFiles(sp))
}

func TestFilePushOnSprites2RetriesParts(t *testing.T) {
	for name, status := range map[string]int{
		"server error":       http.StatusInternalServerError,
		"unavailable":        http.StatusServiceUnavailable,
		"dropped connection": 0,
	} {
		t.Run(name, func(t *testing.T) {
			smallParts(t)

			api, sp, _ := newSprites2API(t)
			api.failFSWrite = 3
			api.failFSWriteStatus = status
			src := localTree(t, map[string]string{"big": strings.Repeat("x", 30)})

			e := newEnv(t, newFilePush(), "--sprite", "dev", filepath.Join(src, "big"), "big")
			require.NoError(t, runFilePush(e.ctx, api.session()))

			assert.Equal(t, map[string]string{"/home/sprite/big": strings.Repeat("x", 30)}, remoteFiles(sp))
			assert.Equal(t, 7, api.fsWriteAttempts)
		})
	}
}

func TestFilePushOnSprites2KeepsOldFileWhenPartsFail(t *testing.T) {
	smallParts(t)

	api, sp, commands := newSprites2API(t)
	sp.putFile("/home/sprite/big", "old", "644")
	api.failFSWrite = 1
	api.failFSWriteStatus = http.StatusBadRequest
	api.failFSWriteBody = `{"error":"no space left"}`
	src := localTree(t, map[string]string{"big": strings.Repeat("x", 100)})

	e := newEnv(t, newFilePush(), "--sprite", "dev", filepath.Join(src, "big"), "big")
	err := runFilePush(e.ctx, api.session())

	require.ErrorContains(t, err, "no space left")
	assert.Equal(t, map[string]string{"/home/sprite/big": "old"}, remoteFiles(sp))

	for _, command := range commands() {
		assert.NotContains(t, command, " sh join ", "must not join an incomplete upload")
	}
}

func TestFilePushOnSprites2RefusesMountedFilesystems(t *testing.T) {
	smallParts(t)

	api, sp, _ := newSprites2API(t)
	sp.dirs["/data"] = true
	sp.putFile("/data/big", "old", "644")
	api.mountedDir = "/data"
	src := localTree(t, map[string]string{"big": strings.Repeat("x", 100)})

	e := newEnv(t, newFilePush(), "--sprite", "dev", filepath.Join(src, "big"), "/data/big")
	require.ErrorContains(t, runFilePush(e.ctx, api.session()), "/data is on a filesystem mounted inside the sprite")

	assert.Equal(t, map[string]string{"/data/big": "old"}, remoteFiles(sp))
	require.Len(t, api.underMount, 1, "nothing but the empty probe should go under the mount")
	assert.Contains(t, api.underMount[0], ".probe")
}

func TestFilePushOnSprites2RetriesRateLimits(t *testing.T) {
	smallParts(t)

	api, sp, _ := newSprites2API(t)
	api.failFSWrite = 5
	api.failFSWriteStatus = http.StatusTooManyRequests
	api.failFSWriteBody = `{"error":"rate_limited"}`

	// The push fails at the join, so this covers the cleanup too. Each command
	// is refused once.
	var refused []string
	api.refuseExec = func(args []string) bool {
		kind := ""

		switch {
		case pushMode(args) == "join":
			kind = "join"
		case pushMode(args) == "clean":
			kind = "clean"
		case strings.HasSuffix(args[len(args)-1], ".probe"):
			kind = "probe"
		}

		if kind == "" || slices.Contains(refused, kind) {
			return false
		}

		refused = append(refused, kind)

		return true
	}

	run := api.exec
	api.exec = func(c *execConn) {
		if pushMode(c.query["cmd"]) == "join" {
			c.stderr("disk is read-only\n")
			c.exit(1)

			return
		}

		run(c)
	}

	src := localTree(t, map[string]string{"big": strings.Repeat("x", 40)})

	e := newEnv(t, newFilePush(), "--sprite", "dev", filepath.Join(src, "big"), "big")
	require.ErrorContains(t, runFilePush(e.ctx, api.session()), "disk is read-only")

	assert.Equal(t, []string{"probe", "join", "clean"}, refused)
	assert.Empty(t, remoteFiles(sp))
}

func TestFilePushOnSprites2RejectsAlteredParts(t *testing.T) {
	smallParts(t)

	api, sp, _ := newSprites2API(t)
	sp.putFile("/home/sprite/big", "old", "644")
	src := localTree(t, map[string]string{"big": strings.Repeat("x", 40)})

	run := api.exec
	api.exec = func(c *execConn) {
		if pushMode(c.query["cmd"]) == "join" {
			api.mu.Lock()
			for name, file := range sp.files {
				if strings.HasSuffix(name, ".3") {
					file.data = []byte(strings.Repeat("y", len(file.data)))
				}
			}
			api.mu.Unlock()
		}

		run(c)
	}

	e := newEnv(t, newFilePush(), "--sprite", "dev", filepath.Join(src, "big"), "big")
	require.ErrorContains(t, runFilePush(e.ctx, api.session()), "don't match the local file")
	assert.Equal(t, map[string]string{"/home/sprite/big": "old"}, remoteFiles(sp))
}

func TestFilePushOnSprites2InterruptedWhileUploading(t *testing.T) {
	smallParts(t)

	api, sp, commands := newSprites2API(t)
	sp.putFile("/home/sprite/big", "old", "644")
	src := localTree(t, map[string]string{"big": strings.Repeat("x", 400)})

	e := newEnv(t, newFilePush(), "--sprite", "dev", filepath.Join(src, "big"), "big")
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()

	// A sprite finishes a write it has received even if the client has gone,
	// so the push has to wait for it rather than clean up too early.
	api.onFSWrite = func(r *http.Request) {
		if ctx.Err() != nil {
			return
		}

		cancel()

		select {
		case <-r.Context().Done():
			t.Error("the push dropped a part that was being written")
		case <-time.After(100 * time.Millisecond):
		}
	}

	require.ErrorIs(t, runFilePush(ctx, api.session()), context.Canceled)

	assert.Equal(t, map[string]string{"/home/sprite/big": "old"}, remoteFiles(sp))
	assert.LessOrEqual(t, api.fsWriteAttempts, filePartWorkers, "no part starts after the interrupt")

	for _, command := range commands() {
		assert.NotContains(t, command, " sh join ", "must not join an incomplete upload")
	}
}

// A sprite that stops ends its commands, which then report success.
func TestFilePushOnSprites2FailsWhenSpriteStopsWhileJoining(t *testing.T) {
	smallParts(t)

	api, sp, _ := newSprites2API(t)
	sp.putFile("/home/sprite/big", "old", "644")
	src := localTree(t, map[string]string{"big": strings.Repeat("x", 40)})

	run := api.exec
	api.exec = func(c *execConn) {
		if pushMode(c.query["cmd"]) == "join" {
			c.exit(0)
			return
		}

		run(c)
	}

	e := newEnv(t, newFilePush(), "--sprite", "dev", filepath.Join(src, "big"), "big")
	require.ErrorContains(t, runFilePush(e.ctx, api.session()), "the sprite stopped before the file was in place")
	assert.Equal(t, map[string]string{"/home/sprite/big": "old"}, remoteFiles(sp))
}

func TestFilePushOnSprites2InterruptedWhileJoining(t *testing.T) {
	smallParts(t)

	api, sp, _ := newSprites2API(t)
	sp.putFile("/home/sprite/big", "old", "644")
	src := localTree(t, map[string]string{"big": strings.Repeat("x", 40)})

	e := newEnv(t, newFilePush(), "--sprite", "dev", filepath.Join(src, "big"), "big")
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()

	run := api.exec
	api.exec = func(c *execConn) {
		if pushMode(c.query["cmd"]) == "join" {
			cancel()
			return
		}

		run(c)
	}

	require.ErrorIs(t, runFilePush(ctx, api.session()), context.Canceled)
	assert.Equal(t, map[string]string{"/home/sprite/big": "old"}, remoteFiles(sp))
}

func TestFilePushOnSprites2WarnsWhenPartsStay(t *testing.T) {
	smallParts(t)

	api, _, _ := newSprites2API(t)
	src := localTree(t, map[string]string{"big": strings.Repeat("x", 40)})

	run := api.exec
	api.exec = func(c *execConn) {
		if pushMode(c.query["cmd"]) != "" {
			c.stderr("disk is read-only\n")
			c.exit(1)

			return
		}

		run(c)
	}

	e := newEnv(t, newFilePush(), "--sprite", "dev", filepath.Join(src, "big"), "big")
	require.ErrorContains(t, runFilePush(e.ctx, api.session()), "disk is read-only")
	assert.Contains(t, e.errOut.String(), "Warning: could not remove the partial upload")
	assert.Contains(t, e.errOut.String(), "Delete /home/sprite/.fly-push-")
}

// TestPushScript runs the script behind a large push in a real shell.
func TestPushScript(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs the stat and mv a sprite has")
	}

	setup := func(t *testing.T) (stage, dest string) {
		t.Helper()

		dir := filepath.Join(t.TempDir(), "a dir")
		require.NoError(t, os.Mkdir(dir, 0o755))

		stage, dest = filepath.Join(dir, ".fly-push-X"), filepath.Join(dir, "the file")
		require.NoError(t, os.WriteFile(dest, []byte("old"), 0o644))
		require.NoError(t, os.WriteFile(stage+".probe", nil, 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "..fly-push-X.3.s2-write-a.tmp"), nil, 0o600))
		require.NoError(t, os.WriteFile(stage+".0", []byte("one "), 0o600))

		for i := 1; i < 12; i++ {
			require.NoError(t, os.WriteFile(stage+"."+strconv.Itoa(i), []byte(fmt.Sprintf("%02d ", i)), 0o600))
		}

		return stage, dest
	}

	joined := sumOf("one 01 02 03 04 05 06 07 08 09 10 11 ")

	names := func(dest string) []string {
		entries, err := os.ReadDir(filepath.Dir(dest))
		require.NoError(t, err)

		var names []string
		for _, entry := range entries {
			names = append(names, entry.Name())
		}

		return names
	}

	t.Run("joins in order", func(t *testing.T) {
		stage, dest := setup(t)
		out, err := exec.Command("sh", "-c", pushScript, "sh", "join", stage, "12", joined, dest).CombinedOutput()
		require.NoError(t, err, string(out))
		assert.Equal(t, "joined\n", string(out))

		data, err := os.ReadFile(dest)
		require.NoError(t, err)
		assert.Equal(t, "one 01 02 03 04 05 06 07 08 09 10 11 ", string(data))

		info, err := os.Stat(dest)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		assert.Equal(t, []string{"the file"}, names(dest))
	})

	t.Run("keeps the old file when a part is missing", func(t *testing.T) {
		stage, dest := setup(t)
		require.NoError(t, os.Remove(stage+".5"))
		require.Error(t, exec.Command("sh", "-c", pushScript, "sh", "join", stage, "12", joined, dest).Run())

		data, err := os.ReadFile(dest)
		require.NoError(t, err)
		assert.Equal(t, "old", string(data))
		assert.Equal(t, []string{"the file"}, names(dest))
	})

	t.Run("replaces a link to a directory", func(t *testing.T) {
		stage, dest := setup(t)
		dir := t.TempDir()
		require.NoError(t, os.Remove(dest))
		require.NoError(t, os.Symlink(dir, dest))
		require.NoError(t, exec.Command("sh", "-c", pushScript, "sh", "join", stage, "12", joined, dest).Run())

		info, err := os.Lstat(dest)
		require.NoError(t, err)
		assert.True(t, info.Mode().IsRegular())

		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Empty(t, entries)
	})

	// The second part is a FIFO, which holds the join in the middle of an
	// append until the cleanup has run.
	t.Run("leaves nothing when cleaned up while joining", func(t *testing.T) {
		stage, dest := setup(t)
		require.NoError(t, os.Remove(stage+".1"))
		require.NoError(t, exec.Command("mkfifo", stage+".1").Run())

		join := exec.Command("sh", "-c", pushScript, "sh", "join", stage, "12", joined, dest)
		require.NoError(t, join.Start())

		fifo, err := os.OpenFile(stage+".1", os.O_WRONLY, 0)
		require.NoError(t, err)
		require.NoError(t, exec.Command("sh", "-c", pushScript, "sh", "clean", stage).Run())
		require.NoError(t, fifo.Close())
		require.Error(t, join.Wait())

		data, err := os.ReadFile(dest)
		require.NoError(t, err)
		assert.Equal(t, "old", string(data))
		assert.Equal(t, []string{"the file"}, names(dest))
	})

	// The FIFO holds the join while a second write of the first part lands.
	t.Run("ignores a first part that lands late", func(t *testing.T) {
		stage, dest := setup(t)
		require.NoError(t, os.Remove(stage+".1"))
		require.NoError(t, exec.Command("mkfifo", stage+".1").Run())

		join := exec.Command("sh", "-c", pushScript, "sh", "join", stage, "12", joined, dest)
		require.NoError(t, join.Start())

		fifo, err := os.OpenFile(stage+".1", os.O_WRONLY, 0)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(stage+".late", []byte("one "), 0o600))
		require.NoError(t, os.Rename(stage+".late", stage+".0"))
		_, err = fifo.WriteString("01 ")
		require.NoError(t, err)
		require.NoError(t, fifo.Close())
		require.NoError(t, join.Wait())

		data, err := os.ReadFile(dest)
		require.NoError(t, err)
		assert.Equal(t, "one 01 02 03 04 05 06 07 08 09 10 11 ", string(data))
		assert.Equal(t, []string{"the file"}, names(dest))
	})

	t.Run("cleans up only its own parts", func(t *testing.T) {
		stage, dest := setup(t)
		require.NoError(t, os.WriteFile(stage+"Y.0", []byte("another push"), 0o600))
		require.NoError(t, exec.Command("sh", "-c", pushScript, "sh", "clean", stage).Run())

		data, err := os.ReadFile(dest)
		require.NoError(t, err)
		assert.Equal(t, "old", string(data))
		assert.Equal(t, []string{".fly-push-XY.0", "the file"}, names(dest))
	})

	t.Run("keeps the old file when a part has the wrong contents", func(t *testing.T) {
		stage, dest := setup(t)
		require.NoError(t, os.WriteFile(stage+".5", []byte("xx "), 0o600))
		out, err := exec.Command("sh", "-c", pushScript, "sh", "join", stage, "12", joined, dest).CombinedOutput()
		require.Error(t, err)
		assert.Contains(t, string(out), "the uploaded parts don't match the local file")

		data, err := os.ReadFile(dest)
		require.NoError(t, err)
		assert.Equal(t, "old", string(data))

		assert.Equal(t, []string{"the file"}, names(dest))
	})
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

func TestUnixMode(t *testing.T) {
	assert.Equal(t, os.ModeDir|0o755, unixMode(0o040755))
	assert.Equal(t, os.FileMode(0o644), unixMode(0o100644))
	assert.Equal(t, os.ModeNamedPipe|0o600, unixMode(0o010600))
}
