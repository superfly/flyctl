package deploystack

import (
	"encoding/json"
	"path"
	"slices"
	"strings"

	"github.com/tailscale/hujson"
)

func markBundle(ctx scope, output string) {
	if dst := absolute(ctx.dir, output); dst != "" {
		ctx.output.root = &layer{prev: ctx.output.root, dst: dst, compiled: "ts-bundle"}
	}
}

// Restrict framework hints to the server output of this specific build.
// The same framework and a tsconfig also occur in mixed JS/TS projects.
func serverBundle(a *analysis, ctx scope, name string) {
	p := manifest(a, ctx, "package.json")
	if p == nil || !p.typed || !regularSource(a, ctx, "tsconfig.json") {
		return
	}
	if name == "ng" {
		if p.analog && typedEntry(a, ctx, "src/main.server") {
			markBundle(ctx, "dist/analog/server/index.mjs")
		}
		return
	}
	if p.nuxt && regularSource(a, ctx, "nuxt.config.ts") && !regularSource(a, ctx, "nuxt.config.js") &&
		(regularSource(a, ctx, "server/tsconfig.json") || regularSource(a, ctx, "src/server/tsconfig.json")) {
		markBundle(ctx, ".output/server/index.mjs")
	}
}

func pnpmDeploy(ctx scope, args []string) {
	for len(args) > 0 && slices.Contains([]string{"--prod", "--legacy", "-P"}, args[0]) {
		args = args[1:]
	}
	if len(args) != 1 || strings.HasPrefix(args[0], "-") || !path.IsAbs(args[0]) || !literal(args[0]) {
		return
	}
	// Include compiler outputs produced earlier in the same RUN. If
	// a mount shadows this package, keep its own view of the input.
	from := ctx.output.root
	for l := ctx.root; l != nil && l.mount; l = l.prev {
		if l.dst == ctx.dir || strings.HasPrefix(ctx.dir, strings.TrimSuffix(l.dst, "/")+"/") || strings.HasPrefix(l.dst, strings.TrimSuffix(ctx.dir, "/")+"/") {
			from = ctx.root
			break
		}
	}
	ctx.output.root = &layer{prev: ctx.output.root, from: from, dst: path.Clean(args[0]), src: ctx.dir, compiled: "deploy"}
}

// Follow a simple Deno task, optionally forwarding to a second task
// that supplies the runtime flags. Do not evaluate shell expressions.
func denoTask(a *analysis, ctx scope, args []string) bool {
	if len(args) == 0 {
		return false
	}
	b := a.files.read(ctx.root, absolute(ctx.dir, "deno.json"), false)
	if b == nil || !a.consume(len(b)) {
		return false
	}
	var cfg struct{ Tasks map[string]json.RawMessage }
	data, err := hujson.Standardize(b)
	if err != nil || json.Unmarshal(data, &cfg) != nil {
		return false
	}
	add(&a.Evidence, "manifest")
	for range 2 {
		var task string
		if json.Unmarshal(cfg.Tasks[args[0]], &task) != nil || strings.ContainsAny(task, ";&|$`<>\\\"'\r\n()") {
			return false
		}
		argv := append(strings.Fields(task), args[1:]...)
		if len(argv) < 3 || argv[0] != "deno" {
			return false
		}
		args = argv[2:]
		switch argv[1] {
		case "task":
			continue
		case "run":
			for len(args) > 0 && strings.HasPrefix(args[0], "-") {
				if !strings.HasPrefix(args[0], "--allow-") && args[0] != "-A" && args[0] != "--no-check" && args[0] != "--allow-all" {
					return false
				}
				args = args[1:]
			}

			return len(args) > 0 && typeScriptFile(args[0]) && regularSource(a, ctx, args[0])
		default:
			return false
		}
	}

	return false
}

// An emulator can launch compiled functions alongside frontend assets.
// Require an explicit functions directory and a resolved TS compilation.
func firebaseFunctions(a *analysis, ctx scope) bool {
	b := a.files.read(ctx.root, absolute(ctx.dir, "firebase.json"), false)
	if b == nil || !a.consume(len(b)) {
		return false
	}
	var cfg struct{ Functions struct{ Source string } }
	if json.Unmarshal(b, &cfg) != nil || !literal(cfg.Functions.Source) {
		return false
	}
	ctx.dir = absolute(ctx.dir, cfg.Functions.Source)
	p := manifest(a, ctx, "package.json")
	if p == nil || !literal(p.main) {
		return false
	}
	_, kind := a.files.resolve(ctx.root, absolute(ctx.dir, p.main))

	return kind == "typescript" || kind == "ts-bundle"
}

// PM2 often starts a generated program from an npm script. Check the
// selected project's compiler output directory and matching source stem.
func pm2TypeScript(a *analysis, ctx scope, entry string) bool {
	if !literal(entry) || path.Ext(entry) != ".js" {
		return false
	}
	_, kind := a.files.resolve(ctx.root, absolute(ctx.dir, entry))
	if kind == "typescript" || kind == "ts-bundle" {
		return true
	}
	p := manifest(a, ctx, "package.json")
	if p == nil || !p.typed || !regularSource(a, ctx, "tsconfig.json") {
		return false
	}
	cmd, _, _ := strings.Cut(p.scripts["build"], "&&")
	if strings.TrimSpace(cmd) != "tsc" {
		return false
	}
	opts, ok := tsOptions(a, ctx, absolute(ctx.dir, "tsconfig.json"), 0)
	if !ok || opts.NoEmit != nil && *opts.NoEmit || opts.OutDir == "" || path.Dir(absolute(ctx.dir, entry)) != opts.OutDir {
		return false
	}
	stem := strings.TrimSuffix(path.Base(entry), ".js")

	return typedEntry(a, ctx, "src/"+stem) || typedEntry(a, ctx, "lib/"+stem)
}

// Follow only literal npm workspace paths and simple compiler scripts.
// An arbitrary workspace glob never triggers a directory walk.
func buildWorkspaces(a *analysis, ctx scope) {
	p := manifest(a, ctx, "package.json")
	if p == nil || len(p.workspaces) == 0 {
		a.partial("dynamic_path")
		return
	}
	for _, sub := range p.workspaces {
		if !a.step() {
			return
		}
		if !literal(sub) || path.IsAbs(sub) || path.Clean(sub) != sub || strings.HasPrefix(sub, ".") {
			a.partial("dynamic_path")
			continue
		}
		w := ctx
		w.dir = absolute(ctx.dir, sub)
		pkg := parseManifest(a, w, "package.json", false)
		if pkg == nil {
			a.partial("dynamic_path")
			continue
		}
		switch pkg.scripts["build"] {
		case "nest build":
			compile(a, w, "nest", []string{"build"})
		case "tsc":
			compile(a, w, "tsc", nil)
		default:
			a.partial("dynamic_command")
		}
	}
}

func launchesIndex(args []string) bool {
	if len(args) < 2 || args[0] != "node" {
		return false
	}
	for args = args[1:]; len(args) > 1; args = args[1:] {
		switch args[0] {
		case "-r", "--require":
			args = args[1:]
		case "--disable-sigusr1", "--enable-source-maps":
		default:
			return false
		}
	}

	return len(args) == 1 && args[0] == "dist/index.js"
}

func customNextServer(a *analysis, ctx scope) bool {
	p := manifest(a, ctx, "package.json")
	if p == nil || !p.next || !regularSource(a, ctx, "server.js") {
		return false
	}
	for _, cmd := range strings.Split(p.scripts["build"], "&&") {
		fields := strings.Fields(cmd)
		if len(fields) >= 2 && fields[0] == "next" && fields[1] == "build" {
			return nextLanguage(a, ctx, false) == "typescript"
		}
	}

	return false
}

// SvelteKit's Node adapter can launch a directory or its index. Bind both
// to the server hook in the build snapshot, before the sources disappear.
func svelteBuild(a *analysis, ctx scope) {
	p := manifest(a, ctx, "package.json")
	if p == nil || !p.svelte || !p.adapterNode || !regularSource(a, ctx, "src/hooks.server.ts") || regularSource(a, ctx, "src/hooks.server.js") {
		return
	}
	markBundle(ctx, "build")
	markBundle(ctx, "build/index.js")
}

// Only a single typed input and explicit executable output establish
// provenance. Browser bundles and standalone dependencies don't qualify.
func bunBuild(a *analysis, ctx scope, args []string) {
	if len(args) == 0 || (args[0] != "compile" && (args[0] != "build" || !slices.Contains(args, "--compile"))) {
		return
	}
	var entry string
	for i := 1; i < len(args); i++ {
		key, _, inline := strings.Cut(args[i], "=")
		switch key {
		case "--compile", "--minify", "--sourcemap", "--production", "--bytecode":
		case "--target", "--outfile":
			if !inline {
				i++
			}
		default:
			if entry != "" || !typeScriptFile(args[i]) {
				return
			}
			entry = args[i]
		}
	}
	if dst := absolute(ctx.dir, option(args, "--outfile")); dst != "" && entry != "" && regularSource(a, ctx, entry) {
		ctx.output.root = &layer{prev: ctx.output.root, dst: dst, compiled: "bun-executable"}
	}
}

func emittedFile(file string) bool {
	switch path.Ext(file) {
	case "", ".js", ".mjs", ".cjs", ".jsx":
		return true
	}
	return false
}

// With allowJs the same output name can come from either input language.
// Inferred roots are weak evidence. A JS file there may be a wrapper or a
// sibling that the compiler didn't include, so don't claim JavaScript.
func emittedLanguage(a *analysis, project scope, file string, inferred bool) string {
	ext := path.Ext(file)
	stem := strings.TrimSuffix(file, ext)
	jsExt, tsExt := ".js", ".ts"
	switch ext {
	case ".mjs":
		jsExt, tsExt = ".mjs", ".mts"
	case ".cjs":
		jsExt, tsExt = ".cjs", ".cts"
	}
	js, ts := false, false
	roots := []string{project.dir}
	if inferred && path.Base(project.dir) != "src" {
		roots = append(roots, path.Join(project.dir, "src"))
	}
	for _, dir := range roots {
		project.dir = dir
		js = js || regularSource(a, project, stem+jsExt) || jsExt == ".js" && regularSource(a, project, stem+".jsx")
		ts = ts || regularSource(a, project, stem+tsExt) || tsExt == ".ts" && regularSource(a, project, stem+".tsx")
	}
	if js == ts || js && inferred {
		return "generated"
	}
	if ts {
		return "typescript"
	}

	return "javascript"
}
