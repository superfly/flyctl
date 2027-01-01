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
		if !active || strings.ContainsAny(line, ";|&`\\") {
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
			// A dynamic linker flag does not obscure a literal -o. Do not
			// infer an implicit binary name from a variable recipe.
			if strings.Contains(line, "$") && !strings.Contains(line, " -o ") {
				continue
			}
			script(a, ctx, line, nil)
		}
	}
}

// Track only named compiler artifacts. A plain shell copy never grants
// access to additional host files. In particular, don't parse a cp source
// as a new Docker context path.
func moveArtifact(a *analysis, ctx scope, cmd string, args []string) {
	if len(args) != 2 || strings.HasPrefix(args[0], "-") || strings.HasPrefix(args[1], "-") {
		return
	}
	src, dst := absolute(ctx.dir, args[0]), absolute(ctx.dir, args[1])
	if dst == "" {
		return
	}
	// Preserve the shape of one opaque Cargo target component. This path
	// is compared against compiler output only, never used for file IO.
	if strings.HasPrefix(args[0], "target/"+dynamic+"$") && ctx.dir != "" {
		src = path.Join(ctx.dir, args[0])
	}
	if src == "" {
		return
	}
	if strings.HasSuffix(args[1], "/") || dst == ctx.dir {
		dst = path.Join(dst, path.Base(src))
	}
	kind := artifactKind(a, ctx.output.root, src)
	if kind == "" {
		// A replacement of known output by an untracked input makes
		// that output opaque. Do not probe the host to resolve the input.
		if artifactKind(a, ctx.output.root, dst) != "" {
			ctx.output.root = &layer{prev: ctx.output.root, dst: dst, external: true}
		}
		return
	}
	if cmd == "mv" && src != dst {
		ctx.output.root = &layer{prev: ctx.output.root, dst: src, external: true}
	}
	ctx.output.root = &layer{prev: ctx.output.root, dst: dst, compiled: kind}
}

// An intervening directory copy may replace an earlier artifact. Stop
// conservatively here, without consulting any source files or mounts.
func artifactKind(a *analysis, l *layer, file string) string {
	for ; l != nil && a.step(); l = l.prev {
		if l.compiled == "workspace" {
			continue
		}
		if file == l.dst && slices.Contains([]string{"go", "rust", "cross-rust", "csharp", "fsharp", "ts-bundle"}, l.compiled) {
			return l.compiled
		}
		if file == l.dst || strings.HasPrefix(file, strings.TrimSuffix(l.dst, "/")+"/") {
			return ""
		}
	}

	return ""
}

// cargo zigbuild can name multiple targets and binaries. Never attribute
// an arbitrary file in the output directory to a Rust build.
func cargoOutputs(a *analysis, ctx scope, args []string, cross bool) {
	p := manifest(a, ctx, "Cargo.toml")
	var bins, targets []string
	for i := 0; i < len(args); i++ {
		k, v, inline := strings.Cut(args[i], "=")
		if k != "--bin" && k != "--target" {
			continue
		}
		if !inline && i+1 < len(args) {
			i++
			v = args[i]
		}
		if v == "" || strings.HasPrefix(v, "-") || strings.Contains(v, "/") || v == "." || v == ".." {
			return
		}
		if k == "--target" {
			targets = append(targets, v)
		} else {
			bins = append(bins, v)
		}
	}
	selected := option(args, "--package", "-p")
	if len(bins) == 0 && p != nil && (selected == "" || selected == p.name) {
		bins = []string{p.name}
	}
	dir := option(args, "--target-dir")
	if dir == "" {
		dir = "target"
	}
	dst := absolute(ctx.dir, dir)
	if dst == "" {
		return
	}
	profile := option(args, "--profile")
	switch {
	case slices.Contains(args, "--release") || slices.Contains(args, "-r"):
		profile = "release"
	case profile == "" || profile == "dev":
		profile = "debug"
	}
	if len(targets) == 0 {
		targets = []string{""}
	}
	for _, bin := range bins {
		if !literal(bin) || strings.Contains(bin, "/") || bin == "." || bin == ".." {
			continue
		}
		if cross {
			ctx.output.root = &layer{prev: ctx.output.root, dst: dst, src: bin, compiled: "cross-rust"}
			continue
		}
		if !literal(profile) || strings.Contains(profile, "/") || profile == "." || profile == ".." {
			continue
		}
		for _, target := range targets {
			if !a.step() {
				return
			}
			kind := "rust"
			if strings.HasPrefix(target, dynamic+"$") {
				kind = "cross-rust"
			} else if target != "" && !literal(target) {
				continue
			}
			file := path.Join(dst, target, profile, bin)
			ctx.output.root = &layer{prev: ctx.output.root, dst: file, compiled: kind}
		}
	}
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
	out := option(args, "-o", "--output")
	standard := out == "" && file != ""
	if standard {
		config, framework := option(args, "-c", "--configuration"), option(args, "-f", "--framework")
		if !literal(config) || !literal(framework) || strings.Contains(config+framework, "/") || option(args, "-r", "--runtime") != "" {
			return
		}
		out = path.Join(path.Dir(file), "bin", config, framework)
	}
	dst := absolute(ctx.dir, out)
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
	// A default publish leaves the build artifacts in the framework
	// directory as well as the deployment files under publish/.
	dirs := []string{dst}
	if standard {
		dirs = append(dirs, path.Join(dst, "publish"))
	}
	for _, dir := range dirs {
		for _, suffix := range []string{"", ".dll"} {
			ctx.output.root = &layer{prev: ctx.output.root, dst: path.Join(dir, name+suffix), compiled: lang}
		}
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
