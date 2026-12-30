// Package projectfile reads local files selected by Machine configuration.
package projectfile

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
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

var (
	errDirectory      = errors.New("expected a regular file, got a directory")
	errOutsideProject = errors.New("must be inside the project")
)

// IsOutsideProject reports a path rejected by the project boundary check.
func IsOutsideProject(err error) bool { return errors.Is(err, errOutsideProject) }

// Directory holds the two spellings of the selected project. Only dir is
// opened. The zero value always opens the current working directory.
type Directory struct {
	dir      string
	selected string

	// A stored release has no local project, even when the caller is in one.
	StoredRelease bool
}

// At uses dir as the root for an explicitly selected project.
func At(dir string) Directory { return Directory{dir: dir} }

// WorkingDirectory remembers the path passed to deploy before Chdir.
// An alias is only a prefix for translating names, never an open target.
func WorkingDirectory(selected string) Directory { return Directory{selected: selected} }

// Read resolves a file selected by configuration under the project directory. Only the
// relative path is passed to os.Root, including for absolute project files.
func (d Directory) Read(base, name string) ([]byte, error) {
	return d.read(base, name, maxFileSize)
}

// FindConfig preserves the deploy root's precedence over files beside --config.
// Keep the returned path relative so a manifest can move with the project.
func (d Directory) FindConfig(configPath string, names []string) (string, error) {
	if d.StoredRelease {
		return "", errors.New("stored release cannot select local files")
	}
	dir := d.dir
	if dir == "" {
		dir = "."
	}
	// --config may live outside the selected project. Only search the
	// project root in that case, never the external config directory.
	path, err := d.projectPath(dir, configPath)
	if errors.Is(err, errOutsideProject) {
		path = ""
	} else if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()

	dirs := []string{""}
	if base, _ := filepath.Split(path); base != "" {
		dirs = append(dirs, base)
	}
	for _, base := range dirs {
		parent, err := d.resolveLinks(root, base)
		if errors.Is(err, errOutsideProject) {
			// The config directory can itself be a link outside the project.
			continue
		}
		if err != nil {
			return "", fmt.Errorf("project directory %q: %w", base, err)
		}
		if parent != "" {
			parent += string(filepath.Separator)
		}
		for _, name := range names {
			// Skip dangling links, but keep the original path as the base
			// for relative build contexts and mounts.
			if _, err := d.resolveLinks(root, parent+name); err == nil {
				return base + name, nil
			} else if !errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("project file %q: %w", base+name, err)
			}
		}
	}

	return "", nil
}

// ReadConfig reads a Compose or Machine config selected by the project.
func (d Directory) ReadConfig(name string) ([]byte, error) {
	return d.read(".", name, maxConfigSize)
}

func (d Directory) read(base, name string, limit int64) ([]byte, error) {
	if d.StoredRelease {
		return nil, fmt.Errorf("stored release cannot read local file %q. Deploy with a local fly.toml", name)
	}
	path := name
	if !filepath.IsAbs(name) && base != "." && base != "" {
		if filepath.VolumeName(name) != "" || strings.HasPrefix(name, "/") || strings.HasPrefix(name, `\`) {
			return nil, fmt.Errorf("project file %q must be inside the project", name)
		}
		// Let os.Root resolve .. after following any directory symlinks.
		path = base + string(filepath.Separator) + name
	}
	rootDir := d.dir
	if rootDir == "" {
		rootDir = "."
	}
	path, err := d.projectPath(rootDir, path)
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
		path, err = d.resolveLinks(root, path)
		if err != nil {
			if errors.Is(err, errOutsideProject) {
				return nil, fmt.Errorf("project file %q %w", name, errOutsideProject)
			}
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
				return nil, fmt.Errorf("project file %q: %w", name, err)
			}

			return nil, fmt.Errorf("project file %q must resolve inside the project: %w", name, err)
		}
		info, err = root.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("project file %q: %w", name, err)
		}
	}

	return readRegular(path, limit, info, root.OpenFile)
}

func (d Directory) projectPath(rootDir, path string) (string, error) {
	if !filepath.IsAbs(path) {
		// Let os.Root evaluate parent segments after following links.
		return path, nil
	}
	dir, err := filepath.Abs(rootDir)
	if err != nil {
		return "", err
	}
	if rel, ok := projectSuffix(dir, path); ok {
		return rel, nil
	}
	// A path remembered before Chdir is only an alias for the same
	// directory. Never resolve arbitrary config paths outside os.Root.
	if d.selected != "" && d.selected != dir {
		current, err := os.Stat(rootDir)
		selected, selectedErr := os.Stat(d.selected)
		if err == nil && selectedErr == nil && os.SameFile(current, selected) {
			if rel, ok := projectSuffix(d.selected, path); ok {
				return rel, nil
			}
			// macOS can report /private/var for a project below /var.
			parent, err := filepath.EvalSymlinks(filepath.Dir(d.selected))
			if err == nil {
				if rel, ok := projectSuffix(filepath.Join(parent, filepath.Base(d.selected)), path); ok {
					return rel, nil
				}
			}
		}
	}
	if physical, err := filepath.EvalSymlinks(dir); err == nil {
		if rel, ok := projectSuffix(physical, path); ok {
			return rel, nil
		}
	}

	return "", fmt.Errorf("project file %q %w", path, errOutsideProject)
}

func projectSuffix(dir, path string) (string, bool) {
	base := strings.TrimSuffix(filepath.ToSlash(dir), "/")
	path = filepath.ToSlash(path)
	if strings.TrimSuffix(path, "/") == base {
		return ".", true
	}
	suffix, ok := strings.CutPrefix(path, base+"/")

	return filepath.FromSlash(strings.TrimLeft(suffix, "/")), ok
}

func (d Directory) resolveLinks(root *os.Root, path string) (string, error) {
	var prefix string
	links := 0
	for rest := filepath.ToSlash(path); rest != ""; {
		part, tail, more := strings.Cut(rest, "/")
		current := prefix + part
		// Check parent segments only after resolving earlier links.
		if part == ".." && !filepath.IsLocal(filepath.FromSlash(current)) {
			return "", errOutsideProject
		}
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
			target, err = d.projectPath(root.Name(), target)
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

// BuildPath resolves a Compose context or Dockerfile for builders that
// need an absolute path. Check every component under the project before
// cleaning "..", including when the Compose path contains symlinks.
func (d Directory) BuildPath(base, name string, directory bool) (string, error) {
	if d.StoredRelease {
		return "", errors.New("stored release cannot select local build paths")
	}
	if name == "" || filepath.VolumeName(name) != "" || strings.HasPrefix(name, "/") || strings.HasPrefix(name, "\\") {
		return "", errors.New("expected a relative path inside the project")
	}
	dir := d.dir
	if dir == "" {
		dir = "."
	}
	if base != "" {
		name = base + string(filepath.Separator) + name
	}
	path, err := d.projectPath(dir, name)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	path, err = d.resolveLinks(root, path)
	if err != nil {
		return "", err
	}
	info, err := root.Stat(path)
	if err != nil {
		return "", err
	}
	if directory && !info.IsDir() {
		return "", fmt.Errorf("%q is not a directory", path)
	}
	if !directory && !info.Mode().IsRegular() {
		return "", fmt.Errorf("%q is not a regular file", path)
	}

	return filepath.Abs(filepath.Join(dir, path))
}
