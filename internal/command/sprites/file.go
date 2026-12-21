package sprites

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/google/shlex"
	"github.com/spf13/cobra"
	sprites "github.com/superfly/sprites-go"

	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/iostreams"
)

// remoteHome is the directory relative remote paths are resolved against.
const remoteHome = "/home/sprite"

const fileWriteAttempts = 3

// fileWriteRetryDelay is a variable so tests need not wait between attempts.
var fileWriteRetryDelay = 500 * time.Millisecond

func newFile() *cobra.Command {
	const (
		short = "Copy files to and from a sprite, or edit one in place"

		long = `Manage files in a sprite.

Remote paths may be written as <sprite>:<path> to name the sprite inline.
Relative remote paths are resolved against ` + remoteHome + `.
`
	)

	cmd := command.New("file", short, long, nil)
	cmd.Aliases = []string{"files"}

	cmd.AddCommand(
		newFileEdit(),
		newFilePush(),
		newFilePull(),
	)

	return cmd
}

// remotePath is a path in a particular sprite.
type remotePath struct {
	sprite *sprites.Sprite
	path   string

	// sprites2 is set when the sprite runs on Sprites 2, which can write
	// files but not stat, list or read them.
	sprites2 bool
}

// fs returns the sprite's filesystem. On Sprites 2 its reads run as
// commands in the sprite; see execReadFS.
func (r remotePath) fs(ctx context.Context) sprites.FS {
	fsys := r.sprite.FilesystemAt(remoteHome)
	if r.sprites2 {
		return &execReadFS{FS: fsys, ctx: ctx, sprite: r.sprite}
	}

	return fsys
}

// parseRemotePath splits an optional "<sprite>:" prefix off a remote path. A
// path without one uses the command's target sprite, which is resolved once
// and only when needed. Each sprite is looked up once to see whether it runs
// on Sprites 2.
func parseRemotePaths(ctx context.Context, s *session, args []string) ([]remotePath, error) {
	paths := make([]remotePath, len(args))

	var fallback *sprites.Sprite

	for i, arg := range args {
		if name, ok := inlineSprite(arg); ok {
			paths[i] = remotePath{sprite: s.Client.Sprite(name), path: strings.TrimPrefix(arg, name+":")}
			continue
		}

		if fallback == nil {
			sprite, err := s.sprite(ctx, "")
			if err != nil {
				return nil, err
			}

			fallback = sprite
		}

		paths[i] = remotePath{sprite: fallback, path: arg}
	}

	backends := map[string]bool{}

	for i := range paths {
		name := paths[i].sprite.Name()

		sprites2, ok := backends[name]
		if !ok {
			// A failed lookup leaves the file API in use, so the command
			// reports its own error, such as a rejected token.
			backend, err := s.spriteBackend(ctx, name)
			sprites2 = err == nil && backend == "sprites_2"
			backends[name] = sprites2
		}

		paths[i].sprites2 = sprites2
	}

	return paths, nil
}

func newFileEdit() *cobra.Command {
	const (
		short = "Edit a file in a sprite with your local editor"

		long = `Download a file from a sprite, open it in $VISUAL or $EDITOR, and upload it
if it changed.

When stdin is not a terminal, the new contents are read from it instead. Empty
input is refused rather than emptying the file.
`
	)

	cmd := newCommand("edit [flags] [<sprite>:]<path>", short, long, runFileEdit)
	setSpriteArgs(cmd, spriteArgsPath)
	cmd.Args = cobra.ExactArgs(1)

	return streaming(cmd)
}

func runFileEdit(ctx context.Context, s *session) error {
	ios := iostreams.FromContext(ctx)

	targets, err := parseRemotePaths(ctx, s, flag.Args(ctx))
	if err != nil {
		return err
	}

	target := targets[0]
	fsys := target.fs(ctx)

	info, err := fsys.Stat(target.path)
	if err != nil {
		return fmt.Errorf("%s: %w", target.path, err)
	}

	if info.IsDir() {
		return fmt.Errorf("%s is a directory", target.path)
	}

	data, err := readRemoteFile(ctx, fsys, target.path)
	if err != nil {
		return fmt.Errorf("failed to read %s: %w", target.path, err)
	}

	// Open an editor whenever there is a terminal to type into. Only take the
	// new contents from stdin when something is really piped in, and never
	// let an empty pipe, such as </dev/null, blank the file.
	var edited []byte
	if ios.IsStdinTTY() {
		edited, err = editLocally(ctx, data, path.Ext(target.path))
	} else {
		edited, err = io.ReadAll(ios.In)

		if err == nil && len(edited) == 0 {
			return flyerr.WithSuggestion(
				errors.New("no new contents on stdin, so the file was left unchanged"),
				"Pipe the new contents in, or run this in a terminal to use an editor. "+
					"To empty a file, use 'fly sprites exec -- truncate -s 0 <path>'.",
			)
		}
	}

	if err != nil {
		return err
	}

	if bytes.Equal(edited, data) {
		fmt.Fprintln(ios.Out, "No changes made.")
		return nil
	}

	if err := fsys.WriteFileContext(ctx, target.path, edited, info.Mode()); err != nil {
		return uploadError(err, "", target.path, len(edited))
	}

	fmt.Fprintf(ios.Out, "Updated %s\n", target.path)

	return nil
}

// editLocally opens data in the user's editor and returns the saved contents.
func editLocally(ctx context.Context, data []byte, ext string) ([]byte, error) {
	editor, err := findEditor()
	if err != nil {
		return nil, err
	}

	tmp, err := os.CreateTemp("", "sprite-edit-*"+ext)
	if err != nil {
		return nil, fmt.Errorf("failed to create a temporary file: %w", err)
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck

	if _, err := tmp.Write(data); err != nil {
		tmp.Close() //nolint:errcheck
		return nil, fmt.Errorf("failed to write the temporary file: %w", err)
	}

	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("failed to write the temporary file: %w", err)
	}

	cmd := exec.CommandContext(ctx, editor[0], append(editor[1:], tmp.Name())...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("the editor exited with an error, so nothing was uploaded: %w", err)
	}

	return os.ReadFile(tmp.Name())
}

// findEditor returns the editor command line from $VISUAL or $EDITOR, falling
// back to vi or nano.
func findEditor() ([]string, error) {
	for _, key := range []string{"VISUAL", "EDITOR"} {
		if value := os.Getenv(key); value != "" {
			fields, err := shlex.Split(value)
			if err != nil || len(fields) == 0 {
				return nil, fmt.Errorf("could not parse $%s (%q)", key, value)
			}

			return fields, nil
		}
	}

	for _, fallback := range []string{"vi", "nano"} {
		if _, err := exec.LookPath(fallback); err == nil {
			return []string{fallback}, nil
		}
	}

	return nil, flyerr.WithSuggestion(errors.New("no editor found"), "Set $EDITOR to your preferred editor.")
}

func transferFlags(parentsWhere string) []flag.Flag {
	return []flag.Flag{
		flag.JSONOutput(),
		flag.Bool{
			Name:        "parents",
			Shorthand:   "p",
			Description: "Create missing parent directories " + parentsWhere,
		},
		flag.Bool{
			Name: "recursive",
			// No -r shorthand: -r is --region everywhere else in flyctl.
			Description: "Copy directories recursively",
		},
	}
}

// transferLog reports the files a push or pull copies and skips: as it goes,
// one path per line, or with --json as one object at the end.
type transferLog struct {
	out    io.Writer
	errOut io.Writer
	json   bool

	Copied  []string       `json:"copied"`
	Skipped []skippedEntry `json:"skipped"`
}

type skippedEntry struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

func newTransferLog(ctx context.Context) *transferLog {
	return &transferLog{
		out:     iostreams.FromContext(ctx).Out,
		errOut:  iostreams.FromContext(ctx).ErrOut,
		json:    jsonOutput(ctx),
		Copied:  []string{},
		Skipped: []skippedEntry{},
	}
}

func (l *transferLog) copied(path string) {
	l.Copied = append(l.Copied, path)

	if !l.json {
		fmt.Fprintln(l.out, path)
	}
}

func (l *transferLog) skipped(path, reason string) {
	l.Skipped = append(l.Skipped, skippedEntry{Path: path, Reason: reason})

	if !l.json {
		fmt.Fprintf(l.out, "skipping %s: %s\n", path, reason)
	}
}

// passedOver records an entry a push leaves out on purpose, such as a socket,
// with a warning on stderr. Unlike skipped, it does not fail the copy.
func (l *transferLog) passedOver(path, reason string) {
	l.Skipped = append(l.Skipped, skippedEntry{Path: path, Reason: reason})

	fmt.Fprintf(l.errOut, "Warning: skipping %s: %s\n", path, reason)
}

// finish writes the JSON report, if --json asked for one.
func (l *transferLog) finish() error {
	if !l.json {
		return nil
	}

	return writeJSON(l.out, l)
}

func newFilePush() *cobra.Command {
	const (
		short = "Copy local files into a sprite"

		long = `Copy one or more local files or directories into a sprite.

The last argument is the remote destination. With several sources it is a
directory that each source is copied into.

Symlinks to files are followed: the sprite gets a copy of the file they point
to. Dangling symlinks, symlinks to directories inside a copied directory, and
special files such as sockets and devices are skipped with a warning; they
are listed under "skipped" with --json and do not fail the copy.
`
	)

	cmd := newCommand("push [flags] <source>... [<sprite>:]<path>", short, long, runFilePush)
	setSpriteArgs(cmd, spriteArgsPath)
	cmd.Args = cobra.MinimumNArgs(2)
	cmd.Example = `  fly sprites file push -s my-sprite ./config.yml /etc/app/config.yml
  fly sprites file push ./config.yml my-sprite:/etc/app/config.yml
  fly sprites file push -s my-sprite ./a.txt ./b.txt /tmp/uploads/
  fly sprites file push -s my-sprite --recursive ./dist/ /srv/app/
  fly sprites file push -s my-sprite -p ./app.conf /etc/nested/dir/app.conf`

	flag.Add(cmd, transferFlags("in the sprite")...)

	return cmd
}

func runFilePush(ctx context.Context, s *session) error {
	log := newTransferLog(ctx)

	var (
		args      = flag.Args(ctx)
		sources   = args[:len(args)-1]
		parents   = flag.GetBool(ctx, "parents")
		recursive = flag.GetBool(ctx, "recursive")
	)

	targets, err := parseRemotePaths(ctx, s, args[len(args)-1:])
	if err != nil {
		return err
	}

	target := targets[0]
	fsys := target.fs(ctx)

	// Uploads create missing directories, so without --parents check that the
	// directory the files go into is really there rather than silently
	// creating it. A destination written with a trailing slash is that
	// directory; otherwise it is the destination's parent.
	if !parents {
		parent := strings.TrimSuffix(target.path, "/")
		if len(sources) == 1 && !strings.HasSuffix(target.path, "/") {
			parent = path.Dir(parent)
		}

		if parent == "" {
			parent = "/"
		}

		switch _, err := fsys.Stat(parent); {
		case errors.Is(err, fs.ErrNotExist):
			return flyerr.WithSuggestion(
				fmt.Errorf("remote directory %s does not exist", parent),
				"Pass --parents to create it.",
			)
		case err != nil:
			return fmt.Errorf("failed to check remote directory %s: %w", parent, err)
		}
	}

	// A destination that is an existing directory, or is written with a
	// trailing slash, receives the sources under their own names.
	intoDir := len(sources) > 1 || strings.HasSuffix(target.path, "/")
	if !intoDir {
		if info, err := fsys.Stat(target.path); err == nil && info.IsDir() {
			intoDir = true
		}
	}

	for _, source := range sources {
		info, err := os.Stat(source)
		if err != nil {
			return err
		}

		// Reading a FIFO would wait for a writer, and a device may never end.
		if !info.IsDir() && !info.Mode().IsRegular() {
			log.passedOver(source, "not a regular file")
			continue
		}

		dest := target.path
		if intoDir && (!info.IsDir() || len(sources) > 1) {
			base := filepath.Base(filepath.Clean(source))
			if !safeTransferName(base) {
				return fmt.Errorf("cannot copy %q into a directory: specify its resolved path", source)
			}
			dest = path.Join(target.path, base)
		}

		if !info.IsDir() {
			if err := pushFile(ctx, log, fsys, source, dest); err != nil {
				return err
			}

			continue
		}

		if !recursive {
			return flyerr.WithSuggestion(fmt.Errorf("%s is a directory", source), "Pass --recursive to copy directories.")
		}

		if err := pushDir(ctx, log, target, source, dest); err != nil {
			return err
		}
	}

	// What a push leaves out it leaves out on purpose, with a warning, so it
	// is no reason to fail.
	return log.finish()
}

func pushDir(ctx context.Context, log *transferLog, target remotePath, localDir, remoteDir string) error {
	fsys := target.fs(ctx)

	// The source may be a symlink to a directory. WalkDir doesn't follow a
	// symlinked root, so walk what it resolves to. Links inside it are
	// followed to files only (see pushLink). Messages keep the path as given.
	root, err := filepath.EvalSymlinks(localDir)
	if err != nil {
		return err
	}

	// Uploading a file creates its parent directories, so only directories
	// that end up with no files in them need creating.
	empty := map[string]bool{}

	err = filepath.WalkDir(root, func(local string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(root, local)
		if err != nil {
			return err
		}

		remote := path.Join(remoteDir, filepath.ToSlash(rel))

		switch {
		case d.IsDir():
			empty[remote] = true
			delete(empty, path.Dir(remote))

			return nil
		case d.Type()&fs.ModeSymlink != 0:
			if pushLink(log, local, filepath.Join(localDir, rel)) {
				delete(empty, path.Dir(remote))

				return pushFile(ctx, log, fsys, local, remote)
			}

			return nil
		case !d.Type().IsRegular():
			// Devices, sockets and FIFOs have no portable representation
			// over the file API.
			log.passedOver(filepath.Join(localDir, rel), "not a regular file")
			return nil
		default:
			delete(empty, path.Dir(remote))

			return pushFile(ctx, log, fsys, local, remote)
		}
	})
	if err != nil || len(empty) == 0 {
		return err
	}

	dirs := make([]string, 0, len(empty))
	for dir := range empty {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)

	// The directories go to xargs on stdin, NUL-separated, rather than as
	// arguments: Sprites 2 takes at most 128 arguments to a command and also
	// limits how long its request URL can be, and a tree can have any number
	// of empty directories.
	var list bytes.Buffer
	for _, dir := range dirs {
		list.WriteString(dir)
		list.WriteByte(0)
	}

	// The file API has no way to make a directory without putting a file in
	// it, so run mkdir in the sprite. Sprites 2 writes files, and the
	// directories it makes for them, as root, while commands run as the
	// sprite user, so there mkdir needs sudo.
	args := []string{"xargs", "-0", "-r", "mkdir", "-p", "--"}
	if target.sprites2 {
		args = append([]string{"sudo", "-n"}, args...)
	}

	mkdir := target.sprite.CommandContext(ctx, args[0], args[1:]...)
	mkdir.Dir = remoteHome
	mkdir.Stdin = &list

	if output, err := mkdir.CombinedOutput(); err != nil {
		return fmt.Errorf("failed to create empty directories in the sprite: %w: %s", err, strings.TrimSpace(string(output)))
	}

	return nil
}

// pushLink reports whether a symlink found in a pushed directory leads to a
// regular file, whose contents are then copied under the link's name. Other
// links are passed over with a warning naming display: dangling ones, links
// to special files, and links to directories, which are not followed so that
// a link back up the tree can't make the walk endless.
func pushLink(log *transferLog, local, display string) bool {
	info, err := os.Stat(local)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		log.passedOver(display, "dangling symlink")
	case err != nil:
		log.passedOver(display, "cannot follow symlink: "+err.Error())
	case info.IsDir():
		log.passedOver(display, "symlink to a directory")
	case !info.Mode().IsRegular():
		log.passedOver(display, "symlink to a special file")
	default:
		return true
	}

	return false
}

func pushFile(ctx context.Context, log *transferLog, fsys sprites.FS, local, remote string) error {
	info, err := os.Stat(local)
	if err != nil {
		return err
	}

	if e, ok := fsys.(*execReadFS); ok && info.Size() > maxFileWrite {
		if err := e.pushLarge(ctx, local, remote, info); err != nil {
			return uploadError(err, local, remote, int(info.Size()))
		}

		log.copied(remote)

		return nil
	}

	data, err := os.ReadFile(local)
	if err != nil {
		return err
	}

	if err := writeFileWithRetry(ctx, fsys, remote, data, info.Mode().Perm()); err != nil {
		return uploadError(err, local, remote, len(data))
	}

	log.copied(remote)

	return nil
}

func uploadError(err error, local, remote string, size int) error {
	var apiErr *sprites.APIError
	// A structured message replaces the SDK's HTTP status. Leave legacy
	// string errors, which have no code, as they were.
	if errors.As(err, &apiErr) && apiErr.ErrorCode != "" && apiErr.StatusCode != 0 {
		status := fmt.Sprintf("HTTP %d", apiErr.StatusCode)
		if !strings.Contains(apiErr.Message, status) {
			err = fmt.Errorf("%w (%s)", err, status)
		}
	}

	if apiErr == nil || apiErr.ErrorCode != sprites.ErrCodeFileTooLarge {
		if local == "" {
			return fmt.Errorf("failed to upload %s: %w", remote, err)
		}

		return fmt.Errorf("failed to upload %s to %s: %w", local, remote, err)
	}

	// The SDK's PathError already names the destination.
	if local != "" {
		err = fmt.Errorf("failed to upload %s: %w", local, err)
	}

	if apiErr.RequestID != "" {
		err = fmt.Errorf("%w\nfly-request-id: %s", err, apiErr.RequestID)
	}

	reason := fmt.Sprintf("The file is %s bytes", humanize.Comma(int64(size)))
	if apiErr.MaxBytes > 0 {
		reason += fmt.Sprintf(" and this write accepts at most %s bytes", humanize.Comma(apiErr.MaxBytes))
	}

	return flyerr.WithSuggestion(err, reason+". Compress the file or split it into smaller parts and reassemble them on the Sprite.")
}

func writeFileWithRetry(ctx context.Context, fsys sprites.FS, remote string, data []byte, perm fs.FileMode) error {
	var err error

	for attempt := 1; attempt <= fileWriteAttempts; attempt++ {
		if err = fsys.WriteFileContext(ctx, remote, data, perm); err == nil {
			return nil
		}

		// A file PUT is idempotent, so retry failures that mean the service was
		// unavailable even if the first response was ambiguous.
		if attempt == fileWriteAttempts || !isTransient(err) {
			return err
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(fileWriteRetryDelay):
		}
	}

	return err
}

func newFilePull() *cobra.Command {
	const (
		short = "Copy files out of a sprite"

		long = `Copy one or more files or directories from a sprite to the local machine.

The last argument is the local destination. With several sources it is a
directory that each source is copied into. Sources may come from different
sprites.
`
	)

	cmd := newCommand("pull [flags] [<sprite>:]<path>... <target>", short, long, runFilePull)
	setSpriteArgs(cmd, spriteArgsPath)
	cmd.Args = cobra.MinimumNArgs(2)
	cmd.Example = `  fly sprites file pull -s my-sprite /var/log/app.log .
  fly sprites file pull -s my-sprite /etc/app/config.yml ./config.yml
  fly sprites file pull my-sprite:/tmp/a.txt other-sprite:/tmp/b.txt ./downloads/
  fly sprites file pull -s my-sprite --recursive /srv/app/dist/ ./dist/
  fly sprites file pull -s my-sprite -p /etc/nested/file.conf ./local/nested/file.conf`

	flag.Add(cmd, transferFlags("locally")...)

	return cmd
}

func runFilePull(ctx context.Context, s *session) error {
	log := newTransferLog(ctx)

	var (
		args      = flag.Args(ctx)
		target    = args[len(args)-1]
		parents   = flag.GetBool(ctx, "parents")
		recursive = flag.GetBool(ctx, "recursive")
	)

	sources, err := parseRemotePaths(ctx, s, args[:len(args)-1])
	if err != nil {
		return err
	}

	// As with push, a destination that is a directory, or is written with a
	// trailing separator, receives the sources under their own names.
	intoDir := len(sources) > 1 || strings.HasSuffix(target, "/") || strings.HasSuffix(target, string(filepath.Separator))

	// Like cp, a directory pulled to a directory that already exists goes
	// inside it under its own name, rather than being merged into it and
	// overwriting what is there.
	existingDir := false

	switch info, err := os.Stat(target); {
	case err == nil && info.IsDir():
		intoDir, existingDir = true, true
	case err == nil && len(sources) > 1:
		return errors.New("the target must be a directory when pulling multiple files")
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return err
	case err != nil:
		// The target is new. Its parent must exist, or --parents be given.
		parent := filepath.Dir(filepath.Clean(target))

		if _, statErr := os.Stat(parent); statErr != nil {
			if !parents {
				return flyerr.WithSuggestion(
					fmt.Errorf("local directory %s does not exist", parent),
					"Pass --parents to create it.",
				)
			}

			if err := os.MkdirAll(parent, 0o755); err != nil {
				return err
			}
		}

		// A new target that is to hold the sources is a directory to make.
		if intoDir {
			if err := os.Mkdir(target, 0o755); err != nil {
				return err
			}
		}
	}

	skipped := 0

	for _, source := range sources {
		fsys := source.fs(ctx)

		info, err := fsys.Stat(source.path)
		if err != nil {
			return fmt.Errorf("%s: %w", source.path, err)
		}

		dest := target
		if intoDir && (!info.IsDir() || len(sources) > 1 || existingDir) {
			// Stat resolves relative names such as ".." on the sprite. Using
			// the argument's basename here could escape the local target.
			base := info.Name()
			if !safeTransferName(base) {
				return fmt.Errorf("cannot copy %q into a directory: specify its resolved path", source.path)
			}
			dest = filepath.Join(target, base)
		}

		if !info.IsDir() {
			if err := pullFile(ctx, log, fsys, source.path, dest, info.Mode()); err != nil {
				return err
			}

			continue
		}

		if !recursive {
			return flyerr.WithSuggestion(
				fmt.Errorf("%s is a directory in the sprite", source.path),
				"Pass --recursive to copy directories.",
			)
		}

		n, err := pullDir(ctx, log, fsys, source.path, dest)
		skipped += n

		if err != nil {
			return err
		}
	}

	if err := log.finish(); err != nil {
		return err
	}

	if skipped > 0 {
		where := "above"
		if log.json {
			where = `in "skipped"`
		}

		return fmt.Errorf("%d entries could not be copied; they are listed %s, and are usually symlinks", skipped, where)
	}

	return nil
}

// pullDir copies a remote directory tree. An entry that cannot be read is
// reported and skipped rather than ending the copy: the API lists symlinks as
// ordinary files, so a dangling link, or a link to a directory, only shows
// itself when reading it fails. It returns how many entries were skipped.
func pullDir(ctx context.Context, log *transferLog, fsys sprites.FS, remoteDir, localDir string) (skipped int, err error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	if err := os.MkdirAll(localDir, 0o755); err != nil {
		return 0, err
	}

	entries, err := fsys.ReadDir(remoteDir)
	if err != nil {
		return 0, fmt.Errorf("failed to list %s: %w", remoteDir, err)
	}

	for _, entry := range entries {
		// A remote name must not be able to place a file outside localDir.
		name := entry.Name()
		if !safeTransferName(name) {
			return skipped, fmt.Errorf("refusing to copy remote entry with unsafe name %q", name)
		}

		remote := path.Join(remoteDir, name)
		local := filepath.Join(localDir, name)

		if entry.IsDir() {
			n, err := pullDir(ctx, log, fsys, remote, local)
			skipped += n

			if err != nil {
				return skipped, err
			}

			continue
		}

		info, err := entry.Info()
		if err != nil {
			return skipped, err
		}

		if err := pullFile(ctx, log, fsys, remote, local, info.Mode()); err != nil {
			// An interrupt or a local write failure ends the copy. Anything
			// else is this one entry's problem.
			var pathErr *fs.PathError
			if ctx.Err() != nil || !errors.As(err, &pathErr) || pathErr.Op != "read" {
				return skipped, err
			}

			log.skipped(remote, pathErr.Err.Error())
			skipped++
		}
	}

	return skipped, nil
}

// contextReader is the context-aware read the SDK's filesystem offers beyond
// the FS interface.
type contextReader interface {
	ReadFileContext(ctx context.Context, name string) ([]byte, error)
}

func safeTransferName(name string) bool {
	return name != "." && filepath.IsLocal(name) && !strings.ContainsAny(name, `/\`)
}

func readRemoteFile(ctx context.Context, fsys sprites.FS, name string) ([]byte, error) {
	if cr, ok := fsys.(contextReader); ok {
		return cr.ReadFileContext(ctx, name)
	}

	return fsys.ReadFile(name)
}

func pullFile(ctx context.Context, log *transferLog, fsys sprites.FS, remote, local string, mode fs.FileMode) error {
	// Stop between files when interrupted, and mid-download where the SDK
	// allows it.
	if err := ctx.Err(); err != nil {
		return err
	}

	var (
		data []byte
		err  error
	)

	data, err = readRemoteFile(ctx, fsys, remote)

	if err != nil {
		return fmt.Errorf("failed to download %s: %w", remote, err)
	}

	perm := mode.Perm()
	if perm == 0 {
		perm = 0o644
	}

	if err := os.WriteFile(local, data, perm); err != nil {
		return err
	}

	log.copied(local)

	return nil
}
