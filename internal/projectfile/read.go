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

const (
	// Bound each local file before encoding it in the Machine request.
	maxFileSize = 1 << 20
	// Source files can contain comments, whitespace and unused settings
	// that never become part of the request. Bound their memory separately.
	maxConfigSize = 16 << 20
)

var errDirectory = errors.New("expected a regular file, got a directory")

// Read resolves a file selected by configuration under rootDir. Only the
// relative path is passed to os.Root, including for absolute project files.
func Read(rootDir, base, name string) ([]byte, error) {
	return read(rootDir, base, name, maxFileSize)
}

// ReadConfig reads a Compose or Machine config selected by the project.
func ReadConfig(rootDir, name string) ([]byte, error) {
	return read(rootDir, ".", name, maxConfigSize)
}

func read(rootDir, base, name string, limit int64) ([]byte, error) {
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
		// Rel cleans parent segments before following symlinks. Keep the
		// suffix intact when the path starts at the project directory.
		prefix := strings.TrimSuffix(filepath.ToSlash(rootPath), "/") + "/"
		if suffix, ok := strings.CutPrefix(filepath.ToSlash(path), prefix); ok {
			path = filepath.FromSlash(strings.TrimLeft(suffix, "/"))
		} else {
			if slices.Contains(strings.Split(filepath.ToSlash(path), "/"), "..") {
				return nil, fmt.Errorf("project file %q must be inside the project", name)
			}
			path, err = filepath.Rel(rootPath, path)
			if err != nil {
				return nil, fmt.Errorf("project file %q must be inside the project: %w", name, err)
			}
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

	return readRegular(path, limit, root.Stat, root.OpenFile)
}

// ReadExplicitConfig reads only the path supplied directly via --machine-config.
func ReadExplicitConfig(path string) ([]byte, error) {
	return readRegular(path, maxConfigSize, os.Stat, os.OpenFile)
}

func readRegular(path string, limit int64, stat func(string) (os.FileInfo, error), open func(string, int, os.FileMode) (*os.File, error)) ([]byte, error) {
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

	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("project file %q exceeds %d MiB", path, limit>>20)
	}

	return data, err
}
