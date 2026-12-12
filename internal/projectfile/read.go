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

// Bound memory per local file before encoding it into the Machine config.
const maxSize = 1 << 20

var errDirectory = errors.New("expected a regular file, got a directory")

// Read resolves a file selected by configuration under rootDir. Only the
// relative path is passed to os.Root, including for absolute project files.
func Read(rootDir, base, name string) ([]byte, error) {
	path := name
	if !filepath.IsAbs(name) && base != "." && base != "" {
		if filepath.VolumeName(name) != "" || strings.HasPrefix(name, "/") || strings.HasPrefix(name, `\`) {
			return nil, fmt.Errorf("project file %q must be inside the project", name)
		}
		// Let os.Root resolve .. after following any directory symlinks.
		path = base + string(filepath.Separator) + name
	}
	if filepath.IsAbs(path) {
		rootPath, err := filepath.Abs(rootDir)
		if err != nil {
			return nil, err
		}
		if slices.Contains(strings.Split(filepath.ToSlash(path), "/"), "..") {
			return nil, fmt.Errorf("project file %q must be inside the project", name)
		}
		path, err = filepath.Rel(rootPath, path)
		if err != nil {
			return nil, fmt.Errorf("project file %q must be inside the project: %w", name, err)
		}
	}
	if !filepath.IsLocal(path) {
		return nil, fmt.Errorf("project file %q must be inside the project", name)
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	return readRegular(path, root.Stat, root.OpenFile)
}

// ReadExplicit reads a path supplied directly on the command line. Paths
// selected by a configuration file must use Read instead.
func ReadExplicit(path string) ([]byte, error) {
	return readRegular(path, os.Stat, os.OpenFile)
}

func readRegular(path string, stat func(string) (os.FileInfo, error), open func(string, int, os.FileMode) (*os.File, error)) ([]byte, error) {
	info, err := stat(path)
	if err != nil {
		return nil, fmt.Errorf("project file %q: %w", path, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("project file %q: %w", path, errDirectory)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("project file %q must be a regular file", path)
	}

	flags := os.O_RDONLY
	if runtime.GOOS != "windows" {
		// Do not block if the file is replaced with a FIFO after Stat.
		flags |= syscall.O_NONBLOCK
	}
	f, err := open(path, flags, 0)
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
