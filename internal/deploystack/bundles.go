package deploystack

import (
	"path"
	"slices"
	"strings"
)

// A bundler can package either source language. Only associate a literal
// TypeScript entry with its own output. Never load executable config files.
func bundle(a *analysis, ctx scope, name string, args []string) {
	if len(args) == 0 && (name == "tsup" || name == "tsdown") && regularSource(a, ctx, name+".config.ts") {
		// Config code is opaque. A matching source stem in a typed project
		// is weaker evidence than a literal compiler input.
		for _, dir := range []string{"src", "lib"} {
			if typedEntry(a, ctx, dir+"/index") {
				args = []string{dir + "/index.ts"}
				break
			}
		}
	}
	var entry string
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			continue
		}
		if entry != "" || !typeScriptFile(arg) {
			return
		}
		entry = arg
	}
	if entry == "" || !regularSource(a, ctx, entry) {
		return
	}
	file := option(args, "--outfile")
	if name == "esbuild" && file != "" {
		if dst := absolute(ctx.dir, file); dst != "" {
			ctx.output.root = &layer{prev: ctx.output.root, dst: dst, compiled: "ts-bundle"}
		}
		return
	}
	dir := option(args, "--out-dir", "--outDir", "--outdir")
	if dir == "" && name != "esbuild" {
		dir = "dist"
	}
	if !literal(dir) {
		return
	}
	stem := strings.TrimSuffix(path.Base(entry), path.Ext(entry))
	for _, ext := range []string{".js", ".mjs", ".cjs", ""} {
		if dst := absolute(ctx.dir, path.Join(dir, stem+ext)); dst != "" {
			ctx.output.root = &layer{prev: ctx.output.root, dst: dst, compiled: "ts-bundle"}
		}
	}
}

// Remember the workspace build snapshot. Look up just the project that
// supplied the requested executable, even for a build of many packages.
func workspaceBuild(ctx scope, name string, args []string) {
	if len(args) == 0 || ctx.dir == "" {
		return
	}
	var selected string
	switch {
	case name == "pnpm" && slices.Equal(args, []string{"-r", "build"}):
	case name == "nx" && args[0] == "run" && len(args) > 1:
		parts := strings.Split(args[1], ":")
		if len(parts) < 2 || parts[1] != "build" {
			return
		}
		selected = parts[0]
	case name == "nx" && args[0] == "build" && len(args) > 1:
		selected = args[1]
	case name == "nx" && args[0] == "run-many" && len(args) == 3 && (args[1] == "-t" || args[1] == "--target") && args[2] == "build":
	case name == "turbo" && (slices.Equal(args, []string{"build"}) || slices.Equal(args, []string{"run", "build"})):
	default:
		return
	}
	if selected != "" && (!literal(selected) || strings.Contains(selected, "/")) {
		return
	}
	ctx.output.root = &layer{prev: ctx.output.root, from: ctx.root, dst: ctx.dir, compiled: "workspace", src: selected}
}

func workspaceEntry(a *analysis, l *layer, file string) bool {
	// Nx emits dist/apps/<project>/main.js. Package-local scripts
	// commonly emit apps/<project>/dist/main.js.
	rel := strings.TrimPrefix(file, strings.TrimSuffix(l.dst, "/")+"/")
	parts := strings.Split(rel, "/")
	if len(parts) != 4 {
		return false
	}
	if parts[0] == "dist" {
		parts = parts[1:]
	} else if parts[2] != "dist" && parts[2] != "build" {
		return false
	}
	if parts[0] != "apps" && parts[0] != "packages" || l.src != "" && parts[1] != l.src {
		return false
	}
	base := path.Base(file)
	ext := path.Ext(base)
	if ext != "" && ext != ".js" && ext != ".cjs" && ext != ".mjs" {
		return false
	}
	stem := strings.TrimSuffix(base, ext)
	if stem != "main" && stem != "index" {
		return false
	}
	ctx := scope{root: l.from, dir: path.Join(l.dst, parts[0], parts[1])}
	if !typedEntry(a, ctx, "src/"+stem) {
		return false
	}
	if parts[2] == "build" {
		p := manifest(a, ctx, "package.json")
		return p != nil && p.scripts["build"] == "tsup" && path.Clean(p.main) == path.Join("build", base)
	}

	return true
}

func typedEntry(a *analysis, ctx scope, stem string) bool {
	return regularSource(a, ctx, "tsconfig.json") && regularSource(a, ctx, stem+".ts") && !regularSource(a, ctx, stem+".js")
}

func generatedPath(entry string) bool {
	for part := range strings.SplitSeq(entry, "/") {
		switch part {
		case "dist", "build", "_build", ".output", ".next":
			return true
		}
	}

	return false
}
