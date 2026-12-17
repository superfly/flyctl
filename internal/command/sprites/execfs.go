package sprites

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/signal"
	"path"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	sprites "github.com/superfly/sprites-go"
	"golang.org/x/sync/errgroup"

	"github.com/superfly/flyctl/iostreams"
)

// execReadFS reads a Sprites 2 sprite's files by running commands in it.
// Sprites 2 has an endpoint to write files but none to stat, list or read
// them, so the reads behind file pull, push and edit run as stat, find and
// cat instead. Writes still go through the embedded file API, in parts for a
// file over its size limit; see writeParts.
//
// The commands run as root through sudo, because that endpoint writes as
// root and the Sprites 1 file API reads as root: a file pushed with mode 0600
// can then be pulled back, as on Sprites 1.
type execReadFS struct {
	sprites.FS

	ctx    context.Context
	sprite *sprites.Sprite
}

// run runs a command as root in the sprite's home directory and returns its
// stdout. A failure carries the command's stderr, which callers turn into a
// *fs.PathError with errorFor.
func (e *execReadFS) run(ctx context.Context, name string, args ...string) ([]byte, string, error) {
	var stdout, stderr bytes.Buffer

	cmd := e.sprite.CommandContext(ctx, "sudo", append([]string{"-n", name}, args...)...)
	cmd.Dir = remoteHome
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()

	return stdout.Bytes(), strings.TrimSpace(stderr.String()), err
}

// errorFor maps a failed command to the error the file API would give:
// fs.ErrNotExist or fs.ErrPermission where the message says so, else the
// command's own message.
func errorFor(op, name, stderr string, err error) error {
	switch {
	case strings.Contains(stderr, "No such file or directory"):
		err = fs.ErrNotExist
	case strings.Contains(stderr, "Permission denied"):
		err = fs.ErrPermission
	case strings.Contains(stderr, "Is a directory"):
		err = errors.New("is a directory")
	case strings.Contains(stderr, "not a regular file"):
		err = errors.New("not a regular file")
	case stderr != "":
		err = errors.New(stderr)
	}

	return &fs.PathError{Op: op, Path: name, Err: err}
}

// operand keeps a path that starts with "-" from being read as an option by
// commands, such as find, that don't accept "--" before paths. An empty path
// is the home directory, as the file API treats it.
func operand(name string) string {
	switch {
	case name == "":
		return "."
	case strings.HasPrefix(name, "-"):
		return "./" + name
	}

	return name
}

// Stat returns the information stat reports for name, following symlinks.
// The name is resolved lexically against the home directory, as the file API
// resolves names such as "..".
func (e *execReadFS) Stat(name string) (fs.FileInfo, error) {
	out, stderr, err := e.run(e.ctx, "stat", "-L", "-c", "%f %s %Y", "--", operand(name))
	if err != nil {
		if e.ctx.Err() != nil {
			return nil, e.ctx.Err()
		}

		return nil, errorFor("stat", name, stderr, err)
	}

	fields := strings.Fields(string(out))
	if len(fields) != 3 {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fmt.Errorf("unexpected stat output %q", out)}
	}

	raw, err1 := strconv.ParseUint(fields[0], 16, 32)
	size, err2 := strconv.ParseInt(fields[1], 10, 64)
	mtime, err3 := strconv.ParseInt(fields[2], 10, 64)

	if err := errors.Join(err1, err2, err3); err != nil {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fmt.Errorf("unexpected stat output %q: %w", out, err)}
	}

	abs := name
	if !path.IsAbs(abs) {
		abs = path.Join(remoteHome, abs)
	}

	return execFileInfo{
		name:  path.Base(path.Clean(abs)),
		size:  size,
		mode:  unixMode(uint32(raw)),
		mtime: time.Unix(mtime, 0),
	}, nil
}

// ReadDir lists a directory with find. Like the file API, it lists a symlink
// as a file without following it; reading it is what shows whether it leads
// to a file.
func (e *execReadFS) ReadDir(name string) ([]fs.DirEntry, error) {
	// The trailing slash makes find follow name when it is a symlink to a
	// directory, as Stat does, and keeps a name such as "!" from being read
	// as part of an expression.
	dir := operand(name)
	if !strings.HasSuffix(dir, "/") {
		dir += "/"
	}

	out, stderr, err := e.run(e.ctx, "find", dir, "-mindepth", "1", "-maxdepth", "1",
		"-printf", `%f\0%y\0%m\0%s\0%T@\0`)
	if err != nil {
		if e.ctx.Err() != nil {
			return nil, e.ctx.Err()
		}

		return nil, errorFor("readdir", name, stderr, err)
	}

	fields := strings.Split(string(out), "\x00")
	if len(fields) > 0 && fields[len(fields)-1] == "" {
		fields = fields[:len(fields)-1]
	}

	if len(fields)%5 != 0 {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: errors.New("unexpected find output")}
	}

	entries := make([]fs.DirEntry, 0, len(fields)/5)

	for i := 0; i < len(fields); i += 5 {
		perm, err1 := strconv.ParseUint(fields[i+2], 8, 32)
		size, err2 := strconv.ParseInt(fields[i+3], 10, 64)
		secs, err3 := strconv.ParseFloat(fields[i+4], 64)

		if err := errors.Join(err1, err2, err3); err != nil {
			return nil, &fs.PathError{Op: "readdir", Path: name, Err: fmt.Errorf("unexpected find output: %w", err)}
		}

		mode := fs.FileMode(perm) & fs.ModePerm

		switch fields[i+1] {
		case "d":
			mode |= fs.ModeDir
		case "p":
			mode |= fs.ModeNamedPipe
		case "s":
			mode |= fs.ModeSocket
		case "c":
			mode |= fs.ModeDevice | fs.ModeCharDevice
		case "b":
			mode |= fs.ModeDevice
		}

		entries = append(entries, fs.FileInfoToDirEntry(execFileInfo{
			name:  fields[i],
			size:  size,
			mode:  mode,
			mtime: time.Unix(int64(secs), 0),
		}))
	}

	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	return entries, nil
}

// ReadFile reads a file with cat.
func (e *execReadFS) ReadFile(name string) ([]byte, error) {
	return e.ReadFileContext(e.ctx, name)
}

// readScript reads $1 with cat only when it is a regular file or a symlink to
// one, so a FIFO doesn't hang the read and a device such as /dev/zero doesn't
// stream forever. A missing file is left to cat to report.
const readScript = `if [ -e "$1" ] && [ ! -f "$1" ]; then echo "$1: not a regular file" >&2; exit 1; fi; exec cat -- "$1"`

// ReadFileContext reads a regular file with cat. A failure is a
// *fs.PathError with Op "read", which pullDir treats as this one entry's
// problem.
func (e *execReadFS) ReadFileContext(ctx context.Context, name string) ([]byte, error) {
	out, stderr, err := e.run(ctx, "sh", "-c", readScript, "sh", operand(name))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		return nil, errorFor("read", name, stderr, err)
	}

	return out, nil
}

// maxFileWrite is the most the file API takes in one write on Sprites 2; a
// larger one gets a 413. Larger files go up in parts of filePartSize. Both are
// variables so tests need not write that much.
var (
	maxFileWrite int64 = 16 << 20
	filePartSize int64 = 8 << 20
)

// filePartWorkers is how many parts upload at once. The file API acknowledges
// a write every 24 KiB, which holds one upload to about 3 MiB/s, so parallel
// parts are what make a large push quick. It also bounds the parts held in
// memory.
const filePartWorkers = 8

// filePartAttempts is how many times a request of a large push is tried. A
// push makes hundreds of them, which count toward the sprite's limit on
// commands per minute, so it waits out that limit rather than failing partway.
const filePartAttempts = 8

// filePartGrace is how long parts already being sent may take to finish once
// a push has failed or been interrupted.
const filePartGrace = 10 * time.Second

// joinScript appends parts $1.1 to $1.($2-1) to $1.0, checks that the result
// has the SHA-256 sum $3 and moves it to $4. The first part becomes the file
// because the file API gave it the mode and owner a file written there should
// have. It is renamed first, as an earlier try at writing $1.0 may still land.
// Each part is removed once appended, so the join needs room for one extra part
// rather than a second copy. It removes what is left if it fails, because it
// keeps running when the client goes away: a cleanScript that runs meanwhile
// makes it fail, but the next append would bring the file back. It ends by
// printing "joined", because a command cut short by the sprite stopping can
// report success.
const joinScript = `trap '` + cleanScript + `' EXIT
set -e
mv -- "$1.0" "$1.joined"
i=1
while [ "$i" -lt "$2" ]; do cat -- "$1.$i" >> "$1.joined"; rm -f -- "$1.$i"; i=$((i+1)); done
sum=$(sha256sum < "$1.joined")
if [ "${sum%% *}" != "$3" ]; then echo "the uploaded parts don't match the local file" >&2; exit 1; fi
sync "$1.joined"
mv -fT -- "$1.joined" "$4"
sync "$(dirname -- "$4")"
echo joined`

// cleanScript removes the parts of a push, and the temporary files the file
// API sometimes leaves beside them when it fails to write one. The names go
// through xargs because a very large push has too many for one command.
const cleanScript = `printf "%s\0" "$1".* "${1%/*}/.${1##*/}".* | xargs -0 rm -f --`

// writeParts writes size bytes of r to name in parts, then joins them in the
// sprite. The parts sit beside name, and name is replaced only once the whole
// file is there, as it is when the file API writes a file. A failure removes
// the parts.
func (e *execReadFS) writeParts(ctx context.Context, name string, r io.Reader, size int64, perm fs.FileMode) (err error) {
	stage := operand(strings.TrimSuffix(path.Dir(name), "/") + "/.fly-push-" + rand.Text())
	parts := int((size + filePartSize - 1) / filePartSize)

	defer func() {
		if err == nil {
			return
		}

		// An interrupted push has a canceled context and still has to clean up.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()

		if _, _, cleanErr := e.runRetry(ctx, "sh", "-c", cleanScript, "sh", stage); cleanErr != nil {
			left := stage
			if !path.IsAbs(left) {
				left = path.Join(remoteHome, left)
			}

			// The spinner would erase part of the warning.
			ios := iostreams.FromContext(ctx)
			ios.StopProgressIndicator()
			fmt.Fprintf(ios.ErrOut,
				"Warning: could not remove the partial upload from the sprite: %v. Delete %s.* there.\n", cleanErr, left)
		}
	}()

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(filePartWorkers)

	// The file API finishes a write it has received in full even if the client
	// has gone, which would put a part back after the cleanup. So a push that
	// stops starts no new parts but lets the ones being sent finish.
	sending, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()

	context.AfterFunc(gctx, func() { time.AfterFunc(filePartGrace, cancel) })

	// The file API doesn't see filesystems mounted inside the sprite: it writes
	// to the directory underneath, where the join would not find the parts and
	// the cleanup would leave them. Send an empty file first to find out.
	probe := stage + ".probe"
	if err := e.writeRetry(gctx, sending, probe, nil, 0o600); err != nil {
		return err
	}

	if err := retryRequest(gctx, notStarted, func() error { _, err := e.Stat(probe); return err }); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%s is on a filesystem mounted inside the sprite, which uploads can't reach. "+
				"Push the file to another directory and move it there", path.Dir(name))
		}

		return err
	}

	// The parts are read in order, so this sums exactly what is sent.
	sum := sha256.New()

	for i := range parts {
		if gctx.Err() != nil {
			break
		}

		data := make([]byte, min(filePartSize, size-int64(i)*filePartSize))
		if _, err := io.ReadFull(r, data); err != nil {
			g.Go(func() error { return err })
			break
		}

		sum.Write(data)

		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}

			return e.writeRetry(gctx, sending, stage+"."+strconv.Itoa(i), data, perm)
		})
	}

	if err := g.Wait(); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	out, stderr, err := e.runRetry(ctx, "sh", "-c", joinScript, "sh",
		stage, strconv.Itoa(parts), hex.EncodeToString(sum.Sum(nil)), operand(path.Clean(name)))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return errorFor("write", name, stderr, err)
	}

	if string(out) != "joined\n" {
		return errors.New("the sprite stopped before the file was in place")
	}

	return nil
}

// runRetry is run for a command of a large push, which is tried again if it
// could not be started.
func (e *execReadFS) runRetry(ctx context.Context, name string, args ...string) (stdout []byte, stderr string, err error) {
	err = retryRequest(ctx, notStarted, func() error {
		stdout, stderr, err = e.run(ctx, name, args...)
		return err
	})

	return stdout, stderr, err
}

// writeRetry writes one file of a large push, trying again after a dropped
// connection, a rate limit or a server error. A 500 is how the API answers
// when the sprite has too many writes under way, as during another push.
// Writing a part again is safe even if the last try may still land: it has the
// same contents, and joinScript moves the first part before adding to it. The retries stop when ctx
// is done, and a write under way when sending is.
func (e *execReadFS) writeRetry(ctx, sending context.Context, name string, data []byte, perm fs.FileMode) error {
	retriable := func(err error) bool {
		status := httpStatus(err)
		return status == 0 || status == http.StatusTooManyRequests || status >= 500
	}

	return retryRequest(ctx, retriable, func() error {
		return e.WriteFileContext(sending, name, data, perm)
	})
}

// notStarted reports whether err means the sprite never acted on a request: it
// was unavailable, or a rate limit refused it.
func notStarted(err error) bool {
	return isTransient(err) || httpStatus(err) == http.StatusTooManyRequests
}

// retryRequest calls request until it succeeds or fails with an error that is
// not retriable. It stops early when ctx is done.
func retryRequest(ctx context.Context, retriable func(error) bool, request func() error) error {
	delay := fileWriteRetryDelay

	for attempt := 1; ; attempt++ {
		err := request()
		if err == nil || attempt == filePartAttempts || !retriable(err) {
			return err
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}

		delay = min(2*delay, 8*time.Second)
	}
}

// pushLarge copies a local file that is over the file API's size limit.
func (e *execReadFS) pushLarge(ctx context.Context, local, remote string, info fs.FileInfo) error {
	f, err := os.Open(local)
	if err != nil {
		return err
	}
	defer f.Close()

	// Closing the terminal would otherwise end flyctl on the spot and leave the
	// parts in the sprite. Under nohup the signal stays ignored.
	if !signal.Ignored(syscall.SIGHUP) {
		var stop context.CancelFunc

		ctx, stop = signal.NotifyContext(ctx, syscall.SIGHUP)
		defer stop()
	}

	ios := iostreams.FromContext(ctx)
	ios.StartProgressIndicatorMsg(fmt.Sprintf("Uploading %s (%d MiB)", local, info.Size()>>20))
	defer ios.StopProgressIndicator()

	return e.writeParts(ctx, remote, f, info.Size(), info.Mode().Perm())
}

// unixMode converts a raw st_mode to an fs.FileMode.
func unixMode(raw uint32) fs.FileMode {
	mode := fs.FileMode(raw) & fs.ModePerm

	switch raw & 0o170000 {
	case 0o040000:
		mode |= fs.ModeDir
	case 0o120000:
		mode |= fs.ModeSymlink
	case 0o010000:
		mode |= fs.ModeNamedPipe
	case 0o140000:
		mode |= fs.ModeSocket
	case 0o020000:
		mode |= fs.ModeDevice | fs.ModeCharDevice
	case 0o060000:
		mode |= fs.ModeDevice
	}

	return mode
}

// execFileInfo is an fs.FileInfo built from stat or find output.
type execFileInfo struct {
	name  string
	size  int64
	mode  fs.FileMode
	mtime time.Time
}

func (i execFileInfo) Name() string       { return i.name }
func (i execFileInfo) Size() int64        { return i.size }
func (i execFileInfo) Mode() fs.FileMode  { return i.mode }
func (i execFileInfo) ModTime() time.Time { return i.mtime }
func (i execFileInfo) IsDir() bool        { return i.mode.IsDir() }
func (i execFileInfo) Sys() any           { return nil }
