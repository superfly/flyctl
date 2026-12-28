package launch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/iostreams"
)

// The implicit fly.toml keeps its existing copy/replace behavior. An
// explicit --config or format flag can select a different file, so check
// that destination before creating anything, including on plan resume.
func launchConfigDestination(ctx context.Context, dir string) (*configDestination, error) {
	input := flag.GetAppConfigFilePath(ctx)
	var ext string
	switch {
	case flag.GetBool(ctx, "json"):
		ext = ".json"
	case flag.GetBool(ctx, "yaml"):
		ext = ".yaml"
	case input == "":
		return nil, nil
	}

	output := input
	if output == "" {
		output = appconfig.DefaultConfigFileName
		// A saved manifest supplies its own config. An auto-discovered
		// fly.json or fly.yaml isn't the input in that case.
		if cfg := appconfig.ConfigFromContext(ctx); cfg != nil && flag.GetString(ctx, "from-manifest") == "" {
			input = cfg.ConfigFilePath()
		}
	}
	if ext != "" {
		output = strings.TrimSuffix(output, filepath.Ext(output)) + ext
	}

	return checkConfigDestination(dir, input, output)
}

type configDestination struct {
	path               string // the path launch and deploy use
	dir, name          string // the existing ancestor and the path below it
	ancestor, original fs.FileInfo
}

func checkConfigDestination(dir, input, output string) (*configDestination, error) {
	base, _, err := configParent(dir)
	if err != nil {
		return nil, err
	}

	// LoadAppConfigIfPresent reads relative names from the current directory.
	// Launch writes them under --path, which may be a different directory.
	// Resolve links before cleaning link/../dev.toml, just as the loader does.
	if !filepath.IsAbs(output) {
		// Reject Windows drive-relative and rooted paths. Check containment
		// after resolution so ../app/dev.toml works from inside app.
		if filepath.VolumeName(output) != "" || os.IsPathSeparator(output[0]) {
			return nil, fmt.Errorf("expected an absolute or relative config path, got %s", output)
		}
		output = dir + string(filepath.Separator) + output
	}
	parent, file := filepath.Split(output)
	parent, existing, err := configParent(parent)
	if err != nil {
		return nil, err
	}
	target := filepath.Join(parent, file)
	rel, err := filepath.Rel(base, target)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, fmt.Errorf("--config %s is outside the launch directory %s. Copy it there and pass the copy to --config", input, dir)
	}

	// --path itself can be new (for example with --image). Keep the
	// containment check above relative to the intended app directory,
	// but anchor filesystem operations at the closest existing parent.
	name, err := filepath.Rel(existing, target)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(existing)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	ancestor, err := root.Stat(".")
	if err != nil {
		return nil, err
	}
	dest := &configDestination{path: filepath.Join(dir, rel), dir: existing, name: name, ancestor: ancestor}
	var source fs.FileInfo
	if input != "" {
		source, err = os.Lstat(input)
		if err != nil {
			return nil, err
		}
	}
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return dest, checkWritable(existing, windowsSystemRoot())
	}
	if err != nil {
		return nil, err
	}
	// Only update the selected directory entry. A copy or conversion
	// target could be a hard link to the source.
	if source == nil || !os.SameFile(source, info) || !sameConfigPath(input, parent, file) {
		return nil, fmt.Errorf("cannot write %s: file already exists", output)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("cannot write %s: expected a regular file", output)
	}

	// Probe the file itself without truncating it before app creation.
	f, err := root.OpenFile(name, os.O_WRONLY, 0)
	if err != nil {
		return nil, err
	}
	dest.original = source

	return dest, f.Close()
}

func sameConfigPath(input, parent, file string) bool {
	dir, name := filepath.Split(input)
	if name != file {
		return false
	}
	if dir == "" {
		dir = "."
	}
	from, err := os.Stat(dir)
	if err != nil {
		return false
	}
	to, err := os.Stat(parent)

	return err == nil && os.SameFile(from, to)
}

// A template copied into another --path may need new subdirectories.
// Probe the closest existing parent now and create the rest only at write time.
func configParent(dir string) (parent, existing string, err error) {
	var missing string
	var retrace bool
	for {
		resolved, err := filepath.EvalSymlinks(dir)
		if err == nil {
			parent = filepath.Join(resolved, missing)
			if retrace {
				// A missing component followed by .. can lead back to
				// an existing directory. Resolve that path before use.
				dir, missing, retrace = parent, "", false
				continue
			}

			return parent, resolved, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", "", err
		}
		// Don't mistake a dangling symlink for a directory we can create.
		path := strings.TrimRight(filepath.FromSlash(dir), string(filepath.Separator))
		if _, statErr := os.Lstat(path); !errors.Is(statErr, fs.ErrNotExist) {
			return "", "", err
		}
		var part string
		dir, part = filepath.Split(path)
		if part == "" {
			return "", "", err
		}
		retrace = retrace || part == ".."
		missing = filepath.Join(part, missing)
	}
}

func (state *launchState) writeConfig(ctx context.Context) error {
	state.appConfig.SetConfigFilePath(state.configPath)
	dest := state.configDest
	if dest == nil {
		return state.appConfig.WriteToDisk(ctx, state.configPath)
	}

	var buf bytes.Buffer
	format := strings.TrimPrefix(filepath.Ext(state.configPath), ".")
	if format != "json" && format != "yaml" {
		format = "toml"
	}
	if _, err := state.appConfig.WriteTo(&buf, format); err != nil {
		return err
	}
	if err := dest.write(buf.Bytes()); err != nil {
		return err
	}
	fmt.Fprintf(iostreams.FromContext(ctx).Out, "Wrote config file %s\n", state.configPath)

	return nil
}

// The launch UI and scanner callbacks can run between checking and writing.
// Create exclusively or verify the original file before truncating it.
func (dest *configDestination) write(data []byte) (err error) {
	// --path may itself go through a link. Don't write the original
	// tree if the path handed to deploy now points somewhere else.
	parent, _, err := configParent(filepath.Dir(dest.path))
	if err != nil {
		return err
	}
	expected := filepath.Join(dest.dir, filepath.Dir(dest.name))
	if rel, err := filepath.Rel(expected, parent); err != nil || rel != "." {
		return fmt.Errorf("config directory for %s changed during launch", dest.path)
	}

	root, err := os.OpenRoot(dest.dir)
	if err != nil {
		return err
	}
	defer root.Close()

	ancestor, err := root.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(ancestor, dest.ancestor) {
		return fmt.Errorf("config directory %s changed during launch", dest.dir)
	}

	flags := os.O_WRONLY
	if dest.original == nil {
		if err := root.MkdirAll(filepath.Dir(dest.name), 0o755); err != nil {
			return err
		}
		flags |= os.O_CREATE | os.O_EXCL
	}
	f, err := root.OpenFile(dest.name, flags, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()

	if dest.original != nil {
		info, err := f.Stat()
		if err != nil {
			return err
		}
		if !os.SameFile(info, dest.original) || info.Size() != dest.original.Size() ||
			!info.ModTime().Equal(dest.original.ModTime()) {
			return fmt.Errorf("config file %s changed during launch", f.Name())
		}
		if err := f.Truncate(0); err != nil {
			return err
		}
	}
	_, err = f.Write(data)

	return err
}
