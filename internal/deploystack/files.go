package deploystack

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/moby/patternmatcher"
)

const (
	maxFileSize = 64 << 10
	maxFiles    = 8
)

// Each instruction adds a mapping to the previous snapshot. A RUN sees only
// earlier copies, and a bind mount is discarded at the end of that RUN.
type layer struct {
	prev, from *layer
	src, dst   string
	excluded   *patternmatcher.PatternMatcher
	compiled   string
	external   bool
}

type files struct {
	a             *analysis
	root          fs.ReadLinkFS
	ignore        *patternmatcher.PatternMatcher
	cache         map[string][]byte
	probes, count int
}

func (f *files) init(a *analysis, in Input) {
	f.a = a
	f.cache = make(map[string][]byte)
	if in.Context == nil {
		return
	}
	ignore, err := patternmatcher.New(in.Excludes)
	if err != nil {
		a.partial("ignored_file")
		return
	}
	f.ignore = ignore
	f.root, _ = in.Context.(fs.ReadLinkFS)
	if f.root == nil {
		a.partial("external_input")
	}
}

func literal(name string) bool {
	return name != "" && !strings.ContainsAny(name, "$*?[]\\:\x00") && len(name) <= 4096
}

func absolute(dir, name string) string {
	if !literal(name) {
		return ""
	}
	if path.IsAbs(name) {
		return path.Clean(name)
	}
	if dir == "" {
		return ""
	}

	return path.Join(dir, name)
}

func excluded(pm *patternmatcher.PatternMatcher, name string) bool {
	if pm == nil {
		return false
	}
	match, err := pm.MatchesOrParentMatches(name)
	return err != nil || match
}

// Resolve only a specific container path. In particular COPY . . must never
// trigger a walk of the working tree. Stop on unknown or shadowed mappings.
func (f *files) resolve(l *layer, name string) (source, compiled string) {
	if name == "" {
		return "", ""
	}
	for l != nil && f.a.step() {
		current := l
		l = l.prev
		prefix := strings.TrimSuffix(current.dst, "/") + "/"
		if name != current.dst && !strings.HasPrefix(name, prefix) {
			continue
		}
		if current.external {
			return "", ""
		}
		if current.compiled != "" {
			if name == current.dst || current.compiled == "typescript" {
				return "", current.compiled
			}
			continue
		}
		rel := ""
		if name != current.dst {
			rel = strings.TrimPrefix(name, prefix)
		}
		if excluded(current.excluded, rel) || excluded(current.excluded, path.Join(current.src, rel)) {
			continue
		}
		name = path.Join(current.src, rel)
		if current.from != nil {
			l = current.from
			continue
		}
		if fs.ValidPath(name) && name != "." {
			return name, ""
		}

		return "", ""
	}

	return "", ""
}

func (f *files) read(l *layer, name string, required bool) []byte {
	src, _ := f.resolve(l, name)
	if src == "" || f.root == nil {
		if required {
			f.a.partial("missing_file")
		}
		return nil
	}
	if excluded(f.ignore, src) {
		if required {
			f.a.partial("ignored_file")
		}
		return nil
	}
	data, ok := f.cache[src]
	if !ok {
		data = f.open(src)
		f.cache[src] = data
	}
	if required && data == nil {
		f.a.partial("missing_file")
	}

	return data
}

func (f *files) info(name string) fs.FileInfo {
	if f.root == nil || !fs.ValidPath(name) || excluded(f.ignore, name) {
		return nil
	}
	// os.Root confines traversal. Check every component too, so even
	// an in-tree symlink cannot redirect a read into an ignored file.
	parts := strings.Split(name, "/")
	f.probes += len(parts)
	if f.probes > 128 {
		f.a.partial("limit")
		return nil
	}
	for i := range parts {
		info, err := f.root.Lstat(strings.Join(parts[:i+1], "/"))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || info.Mode()&fs.ModeSymlink != 0 {
			f.a.partial("ignored_file")
			return nil
		}
		if i < len(parts)-1 {
			if !info.IsDir() {
				return nil
			}
			continue
		}

		return info
	}

	return nil
}

func (f *files) open(name string) []byte {
	info := f.info(name)
	if info == nil || !info.Mode().IsRegular() {
		return nil
	}
	if info.Size() > maxFileSize || f.count >= maxFiles {
		f.a.partial("limit")
		return nil
	}
	f.count++
	file, err := f.root.Open(name)
	if err != nil {
		return nil
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxFileSize+1))
	if err != nil || len(data) > maxFileSize || bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		f.a.partial("limit")
		return nil
	}

	return data
}
