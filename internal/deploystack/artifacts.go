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
		case len(args) == 0 && strings.HasSuffix(arg, "/...") && strings.HasSuffix(out, "/"):
			dst := absolute(ctx.dir, out)
			src := absolute(ctx.dir, strings.TrimSuffix(arg, "/..."))
			if src != "" && dst != "" {
				ctx.output.root = &layer{prev: ctx.output.root, from: ctx.root, compiled: "go-packages", src: src, dst: dst}
			}

			return ""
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

// Read simple, explicitly selected Make targets and their direct dependencies.
// Accept a single literal filename assignment, never expansions or includes.
func makeTarget(a *analysis, ctx scope, args []string) {
	for _, arg := range args {
		if !literal(arg) || strings.HasPrefix(arg, "-") || strings.Contains(arg, "=") {
			return
		}
	}
	data := a.files.read(ctx.root, absolute(ctx.dir, "Makefile"), false)
	if data == nil || !a.consume(len(data)) || !descend(a, &ctx, "make:") {
		return
	}
	values := map[string]string{}
	resolve := func(s string) string {
		if strings.HasPrefix(s, "$(") && strings.HasSuffix(s, ")") {
			return values[s[2:len(s)-1]]
		}
		return s
	}
	type rule struct{ deps, recipes []string }
	targets := map[string]*rule{}
	var target *rule
	var first string
	var selected bool
	for line := range strings.SplitSeq(string(data), "\n") {
		if !a.step() {
			return
		}
		if strings.HasPrefix(line, "\t") {
			if target != nil {
				target.recipes = append(target.recipes, strings.TrimSpace(strings.TrimPrefix(line, "\t@")))
			}
			continue
		}
		line, _, _ = strings.Cut(line, "#")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		target = nil
		if key, v, ok := strings.Cut(line, "="); ok {
			key = strings.TrimSpace(strings.TrimSuffix(key, ":"))
			v = strings.TrimSpace(v)
			if _, exists := values[key]; exists || !literal(v) || strings.ContainsAny(v, " \t;|&`\"'") {
				v = ""
			}
			values[key] = v

			continue
		}
		name, deps, ok := strings.Cut(line, ":")
		name = strings.TrimSpace(name)
		if !ok || strings.HasPrefix(name, ".") || strings.Contains(name, "%") {
			continue
		}
		name = resolve(name)
		if !selected {
			first, selected = name, true
		}
		if !literal(name) || strings.ContainsAny(name, " \t") {
			continue
		}
		if targets[name] == nil {
			targets[name] = &rule{}
		}
		target = targets[name]
		target.deps = append(target.deps, strings.Fields(deps)...)
	}
	if len(args) == 0 {
		if goal, ok := values[".DEFAULT_GOAL"]; ok {
			first = goal
		}
		args = []string{first}
	}
	// Visit prerequisites before the requested recipes. Limit expansion
	// even when the same large target is repeated on the command line.
	var order []string
	for _, name := range args {
		if t := targets[name]; t != nil {
			for _, dep := range t.deps {
				if !a.step() {
					return
				}
				order = append(order, resolve(dep))
			}
			order = append(order, name)
		}
	}
	seen := map[string]bool{}
	for _, name := range order {
		t := targets[name]
		if t == nil || seen[name] {
			continue
		}
		seen[name] = true
		for _, line := range t.recipes {
			if strings.ContainsAny(line, ";|&`\\") {
				continue
			}
			for {
				first, rest, _ := strings.Cut(line, " ")
				if !strings.Contains(first, "=") {
					break
				}
				line = strings.TrimSpace(rest)
			}
			if cmd, _, _ := strings.Cut(line, " "); cmd != "go" && cmd != "xx-go" && cmd != "cargo" {
				continue
			}
			// Only replace a literal single-word output name. Leave build
			// flags opaque and don't run other commands from the recipe.
			if head, tail, ok := strings.Cut(line, " -o "); ok {
				out, rest, _ := strings.Cut(tail, " ")
				if value := resolve(out); value != "" && value != out {
					line = head + " -o " + value + " " + rest
				}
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
	if strings.HasSuffix(args[1], "/") || dst == ctx.dir || slices.Contains(ctx.output.created, dst) {
		if !literal(path.Base(args[0])) {
			return
		}
		dst = path.Join(dst, path.Base(args[0]))
	}
	if strings.HasSuffix(args[0], ".jar") && ctx.dir != "" {
		input := args[0]
		if !path.IsAbs(input) {
			input = path.Join(ctx.dir, input)
		}
		if kind := packagedArtifact(a, ctx.output.root, input); kind != "" {
			ctx.output.root = &layer{prev: ctx.output.root, dst: dst, compiled: kind}
			return
		}
	}
	// Preserve the shape of one opaque Cargo target component. This path
	// is compared against compiler output only, never used for file IO.
	if ctx.dir != "" && strings.Contains("/"+args[0], "/target/"+dynamic+"$") {
		src = path.Clean(args[0])
		if !path.IsAbs(src) {
			src = path.Join(ctx.dir, src)
		}
	}
	if src == "" {
		return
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
	if len(bins) == 0 && p == nil && selected == "" {
		_, kind := a.files.resolve(ctx.root, absolute(ctx.dir, "Cargo.toml"))
		if bin, ok := strings.CutPrefix(kind, "cargo-bin:"); ok {
			bins = []string{bin}
		}
	}
	if len(bins) == 0 && p != nil && (selected == "" || selected == p.name) {
		bins = p.launchers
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
			if strings.HasPrefix(target, dynamic) {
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

// Only a packaging step with a single visible source language can
// identify a JVM artifact. A Kotlin build script alone says nothing
// about the language of the application.
func jarOutput(a *analysis, ctx scope, dir, artifact string) {
	if ctx.dir == "" {
		return
	}
	var lang string
	for _, candidate := range []string{"java", "kotlin", "scala", "groovy"} {
		src, _ := a.files.resolve(ctx.root, path.Join(ctx.dir, "src/main", candidate))
		if src == "" {
			continue
		}
		if info := a.files.info(src); info == nil || !info.IsDir() {
			continue
		}
		if lang != "" || candidate == "groovy" {
			return
		}
		lang = candidate
	}
	if lang != "" {
		ctx.output.root = &layer{prev: ctx.output.root, dst: path.Join(ctx.dir, dir), src: artifact, compiled: "jar-dir:" + lang}
	}
}

// Match only compiler records, never local files. A later copy or object
// in the selected output directory makes a wildcard ambiguous.
func packagedArtifact(a *analysis, l *layer, src string) string {
	if !path.IsAbs(src) || strings.Contains(src, "/../") || strings.Count(src, "*") > 1 || !literal(strings.Replace(src, "*", "x", 1)) {
		return ""
	}
	src = path.Clean(src)
	for ; l != nil && a.step(); l = l.prev {
		if lang, ok := strings.CutPrefix(l.compiled, "jar-dir:"); ok && l.dst == path.Dir(src) {
			file := path.Base(src)
			if file == "*.jar" || literal(l.src) && (file == l.src+"-*.jar" || file == l.src+".jar") {
				return "jar:" + lang
			}
			return ""
		}
		if l.compiled == "cross-rust" && l.src == "" && strings.Contains(src, "/*/") {
			// Only the target component may vary. Keep the profile and
			// executable literal, including when the target is computed.
			dir := path.Dir(path.Dir(l.dst))
			if strings.HasPrefix(path.Base(dir), dynamic) && src == path.Join(path.Dir(dir), "*", path.Base(path.Dir(l.dst)), path.Base(l.dst)) {
				return "cross-rust"
			}
		}
		if strings.Contains(src, "*") {
			if match, _ := path.Match(src, l.dst); match {
				return ""
			}
		}
		if l.dst == src || l.dst == path.Dir(src) || strings.HasPrefix(src, strings.TrimSuffix(l.dst, "/")+"/") {
			return ""
		}
	}

	return ""
}

// A cargo-chef recipe can carry a single package's binary name across
// stages. It does not produce an executable until a subsequent Cargo build.
func cargoChef(a *analysis, ctx scope, args []string) {
	recipe := absolute(ctx.dir, option(args, "--recipe-path"))
	if recipe == "" || ctx.dir == "" {
		return
	}
	switch args[0] {
	case "prepare":
		p := manifest(a, ctx, "Cargo.toml")
		if p == nil || len(p.launchers) != 1 {
			return
		}
		name := p.launchers[0]
		if literal(name) && path.Base(name) == name {
			ctx.output.root = &layer{prev: ctx.output.root, dst: recipe, compiled: "cargo-recipe:" + name}
		}
	case "cook":
		_, kind := a.files.resolve(ctx.root, recipe)
		if bin, ok := strings.CutPrefix(kind, "cargo-recipe:"); ok {
			ctx.output.root = &layer{prev: ctx.output.root, dst: path.Join(ctx.dir, "Cargo.toml"), compiled: "cargo-bin:" + bin}
		}
	}
}
