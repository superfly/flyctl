package deploystack

import (
	"path"
	"slices"
	"strings"

	"golang.org/x/mod/module"
)

// Preserve the distinction between missing and nonliteral operands.
func option(args []string, names ...string) string {
	for i, arg := range args {
		key, value, inline := strings.Cut(arg, "=")
		if !slices.Contains(names, key) {
			continue
		}
		if !inline && i+1 < len(args) {
			value = args[i+1]
		}
		if !literal(value) || strings.HasPrefix(value, "-") {
			return dynamic
		}

		return value
	}

	return ""
}

func goOutput(a *analysis, ctx scope, args []string) string {
	p := manifest(a, ctx, "go.mod")
	out := option(args, "-o")
	if out != "" && !strings.HasSuffix(out, "/") {
		return out
	}
	// Only a single main package has an implicit executable name.
	pkg := "."
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		switch {
		case slices.Contains([]string{"-o", "-ldflags", "-gcflags", "-tags", "-asmflags", "-installsuffix", "-p", "-mod", "-modfile"}, arg):
			if len(args) == 0 {
				return ""
			}
			args = args[1:]
		case strings.HasPrefix(arg, "-"):
			if strings.HasPrefix(arg, "-buildmode") {
				return ""
			}
		case len(args) != 0 || !literal(arg) || strings.Contains(arg, "..."):
			return ""
		default:
			pkg = arg
		}
	}
	pkg = path.Clean(pkg)
	if pkg == "." {
		pkg = ctx.dir
		if p != nil && p.name != "" {
			pkg = p.name
		}
	}
	if prefix, _, ok := module.SplitPathVersion(pkg); ok {
		pkg = prefix
	}
	name := strings.TrimSuffix(path.Base(pkg), ".go")
	if name == "." || name == "/" || name == "" {
		return ""
	}

	return path.Join(out, name)
}

// Consider only literal Go build recipes on the named target. Never
// expand Make variables, follow includes or execute a Makefile.
func makeTarget(a *analysis, ctx scope, args []string) {
	if len(args) != 1 || !literal(args[0]) || strings.HasPrefix(args[0], "-") {
		return
	}
	data := a.files.read(ctx.root, absolute(ctx.dir, "Makefile"), false)
	if data == nil || !a.consume(len(data)) || !descend(a, &ctx, "make:"+args[0]) {
		return
	}
	active := false
	for line := range strings.SplitSeq(string(data), "\n") {
		if !a.step() {
			return
		}
		if !strings.HasPrefix(line, "\t") {
			active = strings.TrimSpace(line) == args[0]+":"
			continue
		}
		if !active || strings.ContainsAny(line, "$;|&`\\") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "\t@"))
		for {
			first, rest, _ := strings.Cut(line, " ")
			if !strings.Contains(first, "=") {
				break
			}
			line = strings.TrimSpace(rest)
		}
		if strings.HasPrefix(line, "go build ") || line == "go build" {
			script(a, ctx, line, nil)
		}
	}
}

func cargoOutput(a *analysis, ctx scope, args []string, cross bool) string {
	p := manifest(a, ctx, "Cargo.toml")
	bin := option(args, "--bin")
	selected := option(args, "--package", "-p")
	if bin == "" && p != nil && (selected == "" || selected == p.name) {
		bin = p.name
	}
	if !literal(bin) || strings.Contains(bin, "/") || bin == "." || bin == ".." {
		return ""
	}
	dir := option(args, "--target-dir")
	if dir == "" {
		dir = "target"
	}
	if cross {
		// Cross builds often use a dynamic target triple and a symlink
		// to the output profile. Require a matching target tree and binary.
		if dst := absolute(ctx.dir, dir); dst != "" {
			ctx.output.root = &layer{prev: ctx.output.root, dst: dst, src: bin, compiled: "cross-rust"}
		}
		return ""
	}
	profile := option(args, "--profile")
	switch {
	case slices.Contains(args, "--release") || slices.Contains(args, "-r"):
		profile = "release"
	case profile == "" || profile == "dev":
		profile = "debug"
	}

	return path.Join(dir, option(args, "--target"), profile, bin)
}

func dotnetProject(a *analysis, ctx scope, args []string) {
	var file, lang string
	for _, arg := range args {
		switch path.Ext(arg) {
		case ".csproj":
			lang = "csharp"
		case ".fsproj":
			lang = "fsharp"
		default:
			continue
		}
		if file != "" || !literal(arg) {
			return
		}
		file = arg
	}
	var p *project
	if file != "" {
		p = manifest(a, ctx, file)
	}
	if len(args) == 0 || args[0] != "publish" {
		return
	}
	dst := absolute(ctx.dir, option(args, "-o", "--output"))
	if dst == "" {
		return
	}
	if file == "" {
		// Resolve the default assembly name only when a startup command
		// selects a specific file under this publish directory.
		ctx.output.root = &layer{prev: ctx.output.root, from: ctx.root, src: ctx.dir, dst: dst, compiled: "publish"}
		return
	}
	name := strings.TrimSuffix(path.Base(file), path.Ext(file))
	if p != nil && p.name != "" {
		name = p.name
	}
	if !literal(name) || path.Base(name) != name || name == "." || name == ".." {
		return
	}
	for _, suffix := range []string{"", ".dll"} {
		ctx.output.root = &layer{prev: ctx.output.root, dst: path.Join(dst, name+suffix), compiled: lang}
	}
}

func publishedLanguage(a *analysis, l *layer, file string) string {
	name := strings.TrimSuffix(path.Base(file), ".dll")
	ctx := scope{dir: l.src, root: l.from}
	cs, fs := regularSource(a, ctx, name+".csproj"), regularSource(a, ctx, name+".fsproj")
	if cs == fs {
		return ""
	}
	ext, lang := ".csproj", "csharp"
	if fs {
		ext, lang = ".fsproj", "fsharp"
	}
	p := manifest(a, ctx, name+ext)
	if p == nil || p.name != "" && p.name != name {
		return ""
	}

	return lang
}

// Record generated distribution launchers at the destination. A mix
// environment placeholder must never participate in a host path.
func copyDistribution(a *analysis, img, from *image, src, dst string) bool {
	src = strings.TrimSuffix(src, "/")
	if from.gradleDir != "" && len(from.gradleLaunchers) > 0 && literal(src) && path.Clean(src) == src &&
		path.Dir(src) == path.Join(from.gradleDir, "build/install") {
		for _, launcher := range from.gradleLaunchers {
			if launcher == "" {
				launcher = path.Base(src)
			}
			img.root = &layer{prev: img.root, dst: path.Join(dst, "bin", launcher), compiled: "java"}
		}

		return true
	}

	if from.releaseDir == "" {
		return false
	}
	root := path.Join(from.releaseDir, "_build") + "/"
	if !strings.HasPrefix(src, root) {
		return false
	}
	env, rel, _ := strings.Cut(strings.TrimPrefix(src, root), "/")
	name, release := strings.CutPrefix(rel, "rel/")
	if !release || !literal(name) || strings.Contains(name, "/") || name == "." || name == ".." ||
		!literal(env) && env != "${MIX_ENV}" && env != "$MIX_ENV" || env == "." || env == ".." ||
		from.releaseName != "" && name != from.releaseName {
		return false
	}
	img.root = &layer{prev: img.root, dst: path.Join(dst, "bin", name), compiled: "elixir"}
	ctx := scope{dir: from.releaseDir, root: from.root}
	if regularSource(a, ctx, "rel/overlays/bin/server") {
		img.root = &layer{prev: img.root, dst: path.Join(dst, "bin/server"), compiled: "elixir"}
	}

	return true
}

// The default release layout isn't reliable with a custom output option.
func mixRelease(img *image, dir string, args []string) {
	var name string
	for _, arg := range args {
		if arg == "--overwrite" || arg == "--quiet" {
			continue
		}
		if !literal(arg) || strings.HasPrefix(arg, "-") || name != "" {
			return
		}
		name = arg
	}
	img.releaseDir, img.releaseName = dir, name
}
