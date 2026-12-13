package sprites

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	sprites "github.com/superfly/sprites-go"
)

// execReadFS reads a Sprites 2 sprite's files by running commands in it.
// Sprites 2 has an endpoint to write files but none to stat, list or read
// them, so the reads behind file pull, push and edit run as stat, find and
// cat instead. Writes still go through the embedded file API.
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
