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

// Relative config names, like fly.toml, are written under --path even
// when launch read them from a different working directory.
func launchConfigPath(ctx context.Context, dir, name string) string {
	if name == "" {
		name = appconfig.DefaultConfigFileName
	}
	if flag.GetBool(ctx, "json") {
		name = strings.TrimSuffix(name, filepath.Ext(name)) + ".json"
	} else if flag.GetBool(ctx, "yaml") {
		name = strings.TrimSuffix(name, filepath.Ext(name)) + ".yaml"
	}
	if filepath.IsAbs(name) {
		return name
	}

	return filepath.Join(dir, name)
}

// An absolute --config names an existing file. A format change instead
// creates a new file next to it. Neither should overwrite a template
// outside the launch directory or an unrelated config inside it.
type absoluteConfig struct {
	dir, name string
	original  fs.FileInfo
}

func checkAbsoluteConfig(dir, input, output string) (*absoluteConfig, error) {
	// Rel cleans paths. Resolve directory links first so e.g. link/../dev.toml
	// still refers to the file the config loader actually read.
	base, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	parent, file := filepath.Split(output)
	parent, err = filepath.EvalSymlinks(parent)
	if err != nil {
		return nil, err
	}
	name, err := filepath.Rel(base, filepath.Join(parent, file))
	if err != nil || !filepath.IsLocal(name) {
		return nil, fmt.Errorf("--config %s is outside the launch directory %s. Copy it there and pass the copy to --config", input, dir)
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	dest := &absoluteConfig{dir: base, name: name}
	info, err := root.Lstat(name)
	if output != input {
		if errors.Is(err, fs.ErrNotExist) {
			return dest, checkWritable(parent, windowsSystemRoot())
		}
		if err == nil {
			return nil, fmt.Errorf("cannot write %s: file already exists", output)
		}
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("cannot write %s: expected a regular file", output)
	}

	// Probe the file itself without truncating it before app creation.
	f, err := root.OpenFile(name, os.O_WRONLY, 0)
	if err != nil {
		return nil, err
	}
	dest.original, err = f.Stat()

	return dest, errors.Join(err, f.Close())
}

func (state *launchState) writeConfig(ctx context.Context) error {
	state.appConfig.SetConfigFilePath(state.configPath)
	dest := state.absoluteConfig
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
func (dest *absoluteConfig) write(data []byte) (err error) {
	root, err := os.OpenRoot(dest.dir)
	if err != nil {
		return err
	}
	defer root.Close()

	flags := os.O_WRONLY
	if dest.original == nil {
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
		if !os.SameFile(info, dest.original) {
			return fmt.Errorf("config file %s changed during launch", f.Name())
		}
		if err := f.Truncate(0); err != nil {
			return err
		}
	}
	_, err = f.Write(data)

	return err
}
