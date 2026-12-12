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
	path, err := projectPath(rootDir, path)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	info, err := root.Stat(path)
	if err != nil {
		// os.Root rejects absolute symlinks even when they point inside
		// the project. Translate those links without leaving this root.
		path, err = resolveLinks(root, path)
		if err != nil {
			return nil, fmt.Errorf("project file %q: %w", name, err)
		}
		info, err = root.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("project file %q: %w", name, err)
		}
	}

	return readRegular(path, limit, info, root.OpenFile)
}

func projectPath(rootDir, path string) (string, error) {
	if filepath.IsAbs(path) {
		rootPath, err := filepath.Abs(rootDir)
		if err != nil {
			return "", err
		}
		// Rel cleans parent segments before following symlinks. Keep the
		// suffix intact when the path starts at the project directory.
		prefix := strings.TrimSuffix(filepath.ToSlash(rootPath), "/") + "/"
		if suffix, ok := strings.CutPrefix(filepath.ToSlash(path), prefix); ok {
			path = filepath.FromSlash(strings.TrimLeft(suffix, "/"))
		} else {
			if slices.Contains(strings.Split(filepath.ToSlash(path), "/"), "..") {
				return "", fmt.Errorf("project file %q must be inside the project", path)
			}
			path, err = filepath.Rel(rootPath, path)
			if err != nil {
				return "", fmt.Errorf("project file %q must be inside the project: %w", path, err)
			}
		}
	}
	if !filepath.IsLocal(path) {
		return "", fmt.Errorf("project file %q must be inside the project", path)
	}

	return path, nil
}

func resolveLinks(root *os.Root, path string) (string, error) {
	var prefix string
	links := 0
	for rest := filepath.ToSlash(path); rest != ""; {
		part, tail, more := strings.Cut(rest, "/")
		current := prefix + part
		info, err := root.Lstat(filepath.FromSlash(current))
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			if !more {
				return filepath.FromSlash(current), nil
			}
			prefix, rest = current+"/", tail

			continue
		}
		links++
		if links > 40 {
			return "", errors.New("too many symbolic links")
		}
		target, err := root.Readlink(filepath.FromSlash(current))
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(target) {
			target, err = projectPath(root.Name(), target)
			if err != nil {
				return "", err
			}
			prefix = ""
		}
		rest = filepath.ToSlash(target)
		if more {
			rest += "/" + tail
		}
	}

	return filepath.FromSlash(prefix), nil
}

// ReadExplicitConfig reads only the path supplied directly via --machine-config.
func ReadExplicitConfig(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("project file %q: %w", path, err)
	}

	return readRegular(path, maxConfigSize, info, os.OpenFile)
}

func readRegular(path string, limit int64, info os.FileInfo, open func(string, int, os.FileMode) (*os.File, error)) ([]byte, error) {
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
