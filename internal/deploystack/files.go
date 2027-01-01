package deploystack

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/moby/patternmatcher"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const (
	maxFileSize = 64 << 10
	maxFiles    = 8
)

// Each instruction adds a mapping to the previous snapshot. A RUN sees only
// earlier copies, and a bind mount is discarded at the end of that RUN.
type layer struct {
	prev, from   *layer
	src, dst     string
	excluded     *exclusions
	mount        bool
	byName       bool
	implicitRoot bool
	pattern      string
	compiled     string
	external     bool
}

type files struct {
	a             *analysis
	root          fs.ReadLinkFS
	ignore        *exclusions
	startup       bool
	checkAliases  bool
	stats         map[string]fs.FileInfo
	cache         map[string][]byte
	binaries      map[string]bool
	probes, count int
}

func (f *files) init(a *analysis, in Input) {
	f.a = a
	f.cache = make(map[string][]byte)
	f.stats = make(map[string]fs.FileInfo)
	if in.Context == nil {
		return
	}
	ignore, err := newExclusions(in.Excludes)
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

// Check the original pattern list and a conservative folded spelling.
// A host filesystem can resolve aliases the builder never received.
type exclusions struct {
	exact, folded, denied *patternmatcher.PatternMatcher
}

func foldPath(name string) string {
	return cases.Fold().String(norm.NFC.String(name))
}

func newExclusions(patterns []string) (*exclusions, error) {
	if len(patterns) == 0 {
		return nil, nil
	}
	exact, err := patternmatcher.New(patterns)
	if err != nil {
		return nil, err
	}
	normalized := make([]string, len(patterns))
	for i, p := range patterns {
		normalized[i] = foldPath(p)
	}
	folded, err := patternmatcher.New(normalized)
	if err != nil {
		return nil, err
	}

	result := &exclusions{exact: exact, folded: folded}
	if exact.Exclusions() {
		var deny []string
		for _, p := range normalized {
			if !strings.HasPrefix(strings.TrimSpace(p), "!") {
				deny = append(deny, p)
			}
		}
		result.denied, err = patternmatcher.New(deny)
	}

	return result, err
}

func excluded(pm *exclusions, name string) bool {
	if pm == nil {
		return false
	}
	if match, err := pm.exact.MatchesOrParentMatches(name); match || err != nil {
		return true
	}
	match, err := pm.folded.MatchesOrParentMatches(foldPath(name))

	return match || err != nil
}

// A stage source can be a directory without a trailing slash. Its own
// contents or known compiled descendants identify this case.
func (f *files) directory(l *layer, name string) bool {
	for p := l; p != nil && f.a.step(); p = p.prev {
		if strings.HasPrefix(p.dst, name+"/") {
			return true
		}
		if p.dst == name && p.src == "." && !p.external {
			return true
		}
		if p.compiled == "workspace" && (name == p.dst || workspaceProject(p, name) != "") {
			return true
		}
		if p.dst == name && p.compiled != "" {
			return p.compiled == "go-packages" || p.compiled == "typescript" || p.compiled == "allow-js" || p.compiled == "publish" || p.compiled == "nest" || p.compiled == "deploy"
		}
	}
	src, compiled := f.resolve(l, name)
	if compiled == "typescript" {
		return true
	}
	if src != "" {
		info := f.info(src)
		return info != nil && info.IsDir()
	}
	// Unresolved distribution trees may still contain generated JS.
	// This preserves the runtime hint without claiming a source language.
	if compiled == "" && (path.Base(name) == "dist" || strings.HasSuffix(path.Dir(name), "/dist/apps") || strings.HasSuffix(path.Dir(name), "/dist/packages")) {
		return true
	}

	return false
}

// Resolve only a specific container path. In particular COPY . . must never
// trigger a walk of the working tree. Stop on unknown or shadowed mappings.
func (f *files) resolve(l *layer, name string) (source, compiled string) {
	if name == "" {
		return "", ""
	}
	src, lang, _ := f.lookup(l, name)
	return src, lang
}

// COPY merges directories, so a later missing path can fall back to an
// earlier layer. Mounts and opaque inputs shadow everything underneath.
func (f *files) lookup(l *layer, name string) (string, string, bool) {
	generated := false
	for l != nil && f.a.step() {
		current := l
		l = l.prev
		prefix := strings.TrimSuffix(current.dst, "/") + "/"
		if name != current.dst && !strings.HasPrefix(name, prefix) {
			continue
		}
		if current.external {
			return "", "", true
		}
		if strings.HasPrefix(current.compiled, "jar-dir:") {
			if path.Ext(name) == ".jar" {
				if kind := packagedArtifact(f.a, current, name); kind != "" {
					return "", kind, true
				}
			}

			continue
		}
		if current.compiled == "go-packages" {
			if path.Dir(name) == current.dst {
				base := path.Base(name)
				pkg := scope{root: current.from, dir: path.Join(current.src, base)}
				if regularSource(f.a, pkg, "main.go") || regularSource(f.a, pkg, base+".go") {
					return "", "go", true
				}
			}

			continue
		}
		if current.compiled == "allow-js" {
			if name != current.dst && emittedFile(name) {
				kind := emittedLanguage(f.a, scope{dir: current.src, root: current.from}, strings.TrimPrefix(name, prefix), current.implicitRoot)
				return "", kind, true
			}

			continue
		}
		if current.compiled == "nest" {
			if f.startup && emittedFile(name) {
				project := scope{dir: current.dst, root: current.from}
				opts, ok := tsOptions(f.a, project, path.Join(project.dir, "tsconfig.build.json"), 0)
				if opts.OutDir == "" {
					opts.OutDir = path.Join(project.dir, "dist")
				}
				if ok && (opts.NoEmit == nil || !*opts.NoEmit) && strings.HasPrefix(name, opts.OutDir+"/") {
					if opts.AllowJs != nil && *opts.AllowJs {
						if opts.RootDir != "" {
							project.dir = opts.RootDir
						}
						return "", emittedLanguage(f.a, project, strings.TrimPrefix(name, opts.OutDir+"/"), opts.inferred), true
					}

					return "", "typescript", true
				}
			}

			continue
		}
		if current.compiled == "deploy" {
			// pnpm deploy copies a packaged subset. Only carry the
			// package manifest and previously linked compiler outputs.
			if name == current.dst {
				continue
			}
			rel := strings.TrimPrefix(name, prefix)
			src, kind, _ := f.lookup(current.from, path.Join(current.src, rel))
			if rel == "package.json" {
				return src, "", true
			}
			if kind == "typescript" || kind == "ts-bundle" {
				return "", kind, true
			}

			continue
		}
		if current.compiled == "workspace" {
			if workspaceEntry(f.a, current, name) {
				return "", "ts-bundle", true
			}
			continue
		}
		if current.compiled == "cross-rust" && current.src != "" {
			if path.Base(name) == current.src && path.Dir(name) != current.dst && name != current.dst {
				return "", current.compiled, true
			}
			continue
		}
		if current.compiled == "publish" {
			if path.Dir(name) == current.dst {
				if lang := publishedLanguage(f.a, current, name); lang != "" {
					return "", lang, true
				}
			}

			continue
		}
		if current.compiled != "" {
			// An outDir describes possible JavaScript artifacts, not a
			// replacement for unrelated scripts or manifests in that tree.
			ext := path.Ext(name)
			js := ext == "" || ext == ".js" || ext == ".mjs" || ext == ".cjs" || ext == ".jsx"
			if name == current.dst || current.compiled == "typescript" && js {
				return "", current.compiled, true
			}

			continue
		}
		rel := ""
		if name != current.dst {
			rel = strings.TrimPrefix(name, prefix)
		}
		if current.pattern != "" {
			// Test a requested basename only. No directory enumeration.
			if match, _ := path.Match(current.pattern, rel); !match || rel == "" || strings.Contains(rel, "/") {
				continue
			}
			if current.from == nil && f.root == nil {
				return "", "", true
			}
		}
		if excluded(current.excluded, rel) || excluded(current.excluded, path.Join(current.src, rel)) {
			continue
		}
		candidate := path.Join(current.src, rel)
		if current.from != nil {
			src, lang, found := f.lookup(current.from, candidate)
			if found || current.mount {
				return src, lang, true
			}
			// Keep a hint for an otherwise unresolved stage output even
			// if COPY renamed the directory. A real merged file wins.
			generated = generated || lang == "generated" || generatedPath(path.Base(current.src)) || strings.Contains(current.src, "/dist/")

			continue
		}
		if !strings.Contains(candidate, dynamic) && fs.ValidPath(candidate) && candidate != "." && f.root != nil {
			if excluded(f.ignore, candidate) {
				if current.mount {
					return "", "", true
				}
				continue
			}
			if f.info(candidate) != nil {
				return candidate, "", true
			}
		}
		if current.mount {
			return "", "", true
		}
	}

	if generated {
		return "", "generated", false
	}

	return "", "", false
}

func (f *files) read(l *layer, name string, required bool) []byte {
	src, _ := f.resolve(l, name)
	return f.readSource(src, required)
}

func (f *files) readSource(src string, required bool) []byte {
	if src == "" || f.root == nil {
		if required {
			f.a.partial("missing_file")
		}
		return nil
	}
	data, ok := f.cache[src]
	if !ok {
		if !f.startup && f.count >= maxFiles-2 {
			f.a.partial("limit")
			return nil
		}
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
	if info, ok := f.stats[name]; ok {
		return info
	}
	// os.Root confines traversal. Check every component too, so even
	// an in-tree symlink cannot redirect a read into an ignored file.
	parts := strings.Split(name, "/")
	checkAliases := f.checkAliases
	if f.ignore != nil && f.ignore.denied != nil {
		denied, err := f.ignore.denied.MatchesOrParentMatches(foldPath(name))
		checkAliases = checkAliases || denied || err != nil
	}
	if !f.reserve(len(parts)) {
		return nil
	}
	f.stats[name] = nil
	for i := range parts {
		info, err := f.root.Lstat(strings.Join(parts[:i+1], "/"))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || info.Mode()&fs.ModeSymlink != 0 || checkAliases && f.ambiguous(parts[:i+1], info) {
			f.a.partial("ignored_file")
			return nil
		}
		if i < len(parts)-1 {
			if !info.IsDir() {
				return nil
			}
			continue
		}

		f.stats[name] = info

		return info
	}

	return nil
}

// Reserve path probes as well as reads for startup analysis.
func (f *files) reserve(cost int) bool {
	if f.probes+cost > 128 || !f.startup && f.probes+cost > 96 {
		f.a.partial("limit")
		return false
	}
	f.probes += cost

	return true
}

// A negative pattern like !Public can re-include a spelling that the
// builder never received. If the host accepts an alternate case for this
// component, decline the read instead of widening the exception. Lstat
// only examines metadata and never follows the final component.
func (f *files) ambiguous(parts []string, info fs.FileInfo) bool {
	component := parts[len(parts)-1]
	for i, r := range component {
		other := unicode.SimpleFold(r)
		if other == r {
			continue
		}
		// A fold cycle may have more than two members. A filesystem
		// can accept S for s while treating the long s as distinct.
		for ; other != r; other = unicode.SimpleFold(other) {
			if !f.reserve(1) {
				return true
			}
			alt := component[:i] + string(other) + component[i+utf8.RuneLen(r):]
			probe, err := f.root.Lstat(path.Join(strings.Join(parts[:len(parts)-1], "/"), alt))
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil || os.SameFile(info, probe) {
				return true
			}
		}

		return false
	}

	return false
}

// Only inspect a resolved startup executable too large to be a context
// script. Use the same root, exclusions, file budget and symlink checks.
func (f *files) goExecutable(src string) bool {
	if src == "" {
		return false
	}
	info := f.info(src)
	if info == nil || !info.Mode().IsRegular() || info.Size() <= maxFileSize {
		return false
	}
	if goFile, ok := f.binaries[src]; ok {
		return goFile
	}
	if f.count >= maxFiles {
		f.a.partial("limit")
		return false
	}
	f.count++
	if f.binaries == nil {
		f.binaries = make(map[string]bool)
	}
	f.binaries[src] = false
	fd, err := f.root.Open(src)
	if err != nil {
		return false
	}
	defer fd.Close()
	r, ok := fd.(io.ReaderAt)
	if ok && goELF(r, info.Size()) {
		f.binaries[src] = true
		return true
	}

	return false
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

func regularSource(a *analysis, ctx scope, name string) bool {
	src, _ := a.files.resolve(ctx.root, absolute(ctx.dir, name))
	if src == "" {
		return false
	}
	info := a.files.info(src)

	return info != nil && info.Mode().IsRegular()
}
