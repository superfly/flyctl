// Package projectfile reads local files selected by Machine configuration.
package projectfile

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
)

// The entire Machines API request is limited to 1 MiB.
const maxSize = 1 << 20

// ErrDirectory lets Compose ignore directory mounts without a second, unrooted stat.
var ErrDirectory = errors.New("expected a regular file, got a directory")

// Resolve returns a project-relative path without collapsing unchecked components.
func Resolve(base, name string) (string, error) {
	if !filepath.IsLocal(base) || slices.Contains(strings.Split(filepath.ToSlash(base), "/"), "..") {
		return "", fmt.Errorf("project file directory %q must be inside the project", base)
	}
	// Compose mounts may ascend from the known base, but never through a
	// component of the supplied name (e.g. "link/../file").
	relative := filepath.ToSlash(name)
	for base != "." {
		part, rest, _ := strings.Cut(relative, "/")
		if part != "." && part != ".." {
			break
		}
		if part == ".." {
			base = filepath.Dir(base)
		}
		relative = strings.TrimLeft(rest, "/")
		if relative == "" {
			relative = "."
			break
		}
	}
	if !filepath.IsLocal(relative) || slices.Contains(strings.Split(relative, "/"), "..") {
		return "", fmt.Errorf("project file %q must be a relative path inside the project", name)
	}

	return filepath.Join(base, relative), nil
}

// Read resolves a relative name from base, staying inside rootDir.
func Read(rootDir, base, name string) ([]byte, error) {
	path, err := Resolve(base, name)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	// Reject links even when they resolve inside the project. Keep the open
	// rooted as well so a concurrent rename cannot redirect it outside.
	var info os.FileInfo
	var prefix string
	for _, part := range strings.Split(path, string(filepath.Separator)) {
		prefix = filepath.Join(prefix, part)
		info, err = root.Lstat(prefix)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("project file %q uses symbolic link %q", path, prefix)
		}
	}
	if info.IsDir() {
		return nil, fmt.Errorf("project file %q: %w", path, ErrDirectory)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("project file %q must be a regular file", path)
	}

	flags := os.O_RDONLY
	if runtime.GOOS != "windows" {
		// Do not block if the file is replaced with a FIFO after Lstat.
		flags |= syscall.O_NONBLOCK
	}
	f, err := root.OpenFile(path, flags, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, fmt.Errorf("project file %q changed while opening", path)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if len(data) > maxSize {
		return nil, fmt.Errorf("project file %q exceeds 1 MiB", path)
	}

	return data, err
}
