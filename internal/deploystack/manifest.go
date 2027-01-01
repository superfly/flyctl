package deploystack

import (
	"encoding/json"
	"encoding/xml"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"golang.org/x/mod/modfile"
)

type project struct {
	launchers                                      []string
	next, svelte, adapterNode, typed, nuxt, analog bool
	workspaces, deps                               []string
	name, main                                     string
	scripts                                        map[string]string
}

// Keys are exact ecosystem names. Values are fixed wire IDs. Never export a
// package from a private registry or treat a lockfile as direct declarations.
var frameworks = map[string]string{
	"express": "express", "@nestjs/core": "nestjs", "next": "nextjs", "nuxt": "nuxt",
	"@sveltejs/kit": "sveltekit", "@remix-run/node": "remix", "react": "react", "vue": "vue", "@angular/core": "angular",
	"django": "django", "flask": "flask", "fastapi": "fastapi", "rails": "rails", "sinatra": "sinatra",
	"laravel/framework": "laravel", "symfony/framework-bundle": "symfony", "phoenix": "phoenix",
	"github.com/gin-gonic/gin": "gin", "github.com/labstack/echo/v4": "echo", "actix-web": "actix", "axum": "axum",
	"org.springframework.boot": "spring", "Microsoft.AspNetCore.App": "aspnet",
}

func declare(a *analysis, name string) {
	if id := frameworks[name]; id != "" {
		add(&a.Frameworks, id)
		add(&a.Evidence, "framework_dependency")
	}
	if id := toolID(name); id != "" {
		a.observe(tool{id, "project", "declared", false})
	}
}

var (
	gemLine     = regexp.MustCompile(`(?m)^\s*gem\s+['"]([a-zA-Z0-9_-]+)['"]`)
	mixLine     = regexp.MustCompile(`(?m)^\s*\{:(\w+),`)
	gradleName  = regexp.MustCompile(`(?m)^\s*applicationName\s*=\s*['"]([\w.-]+)['"]`)
	gradleMain  = regexp.MustCompile(`(?m)^\s*mainClass(?:\.set\(|\s*=\s*)['"]([a-zA-Z_][\w.]*)['"]`)
	gradleLine  = regexp.MustCompile(`(?m)^\s*(?:implementation|api|runtimeOnly)[ (]+['"]([^:]+):`)
	packageName = regexp.MustCompile(`^([a-zA-Z0-9_.-]+)(?:$|[\[;~!=<> ])`)
)

func manifest(a *analysis, ctx scope, name string) *project {
	return parseManifest(a, ctx, name, true)
}

// Inspecting workspace candidates is separate from recording declarations
// for a package selected by a command.
func parseManifest(a *analysis, ctx scope, name string, record bool) *project {
	data := a.files.read(ctx.root, absolute(ctx.dir, name), false)
	if data == nil || !a.consume(len(data)) {
		return nil
	}
	var p project
	var err error
	deps := []string{}
	switch name {
	case "package.json", "composer.json":
		var pkg struct {
			Name, Main      string
			Workspaces      json.RawMessage
			Scripts         map[string]string
			Dependencies    map[string]any
			DevDependencies map[string]any
		}
		if name == "composer.json" {
			// Composer scripts may also be arrays. Only read require.
			var php struct{ Require map[string]any }
			err = json.Unmarshal(data, &php)
			deps = slices.Collect(maps.Keys(php.Require))
		} else {
			err = json.Unmarshal(data, &pkg)
			p.name, p.main = pkg.Name, pkg.Main
			if len(pkg.Workspaces) != 0 {
				// A literal directory in the workspace list can select a
				// package by path even if its npm name has a scope.
				var dirs []string
				if json.Unmarshal(pkg.Workspaces, &dirs) == nil {
					p.workspaces = dirs
				}
			}
			for _, deps := range []map[string]any{pkg.Dependencies, pkg.DevDependencies} {
				p.adapterNode = p.adapterNode || deps["@sveltejs/adapter-node"] != nil
				p.typed = p.typed || deps["typescript"] != nil
				p.nuxt = p.nuxt || deps["nuxt"] != nil
				p.analog = p.analog || deps["@analogjs/platform"] != nil
			}
			p.scripts = pkg.Scripts
			_, p.next = pkg.Dependencies["next"]
			_, p.svelte = pkg.Dependencies["@sveltejs/kit"]
			if !p.svelte {
				_, p.svelte = pkg.DevDependencies["@sveltejs/kit"]
			}
			deps = slices.Collect(maps.Keys(pkg.Dependencies))
		}
	case "pyproject.toml", "Pipfile", "Cargo.toml":
		var doc struct {
			Package struct {
				Name     string `toml:"name"`
				AutoBins *bool  `toml:"autobins"`
			} `toml:"package"`
			Bins []struct {
				Name string `toml:"name"`
				Path string `toml:"path"`
			} `toml:"bin"`
			Dependencies map[string]any `toml:"dependencies"`
			Packages     map[string]any `toml:"packages"`
			Project      struct {
				Dependencies []string `toml:"dependencies"`
			} `toml:"project"`
			Tool struct {
				Poetry struct {
					Dependencies map[string]any `toml:"dependencies"`
				} `toml:"poetry"`
			} `toml:"tool"`
		}
		err = toml.Unmarshal(data, &doc)
		if name == "Cargo.toml" {
			p.name = doc.Package.Name
			implicit := doc.Package.AutoBins == nil || *doc.Package.AutoBins
			for _, bin := range doc.Bins {
				p.launchers = append(p.launchers, bin.Name)
				if path.Clean(bin.Path) == "src/main.rs" || bin.Name == p.name {
					implicit = false
				}
			}
			if implicit && p.name != "" {
				p.launchers = append(p.launchers, p.name)
			}
			deps = slices.Collect(maps.Keys(doc.Dependencies))
		} else {
			for key := range doc.Packages {
				deps = append(deps, strings.ToLower(key))
			}
			for key := range doc.Tool.Poetry.Dependencies {
				if key != "python" {
					deps = append(deps, strings.ToLower(key))
				}
			}
			for _, dep := range doc.Project.Dependencies {
				if m := packageName.FindStringSubmatch(dep); m != nil {
					deps = append(deps, strings.ToLower(m[1]))
				}
			}
		}
	case "go.mod":
		var mod *modfile.File
		mod, err = modfile.ParseLax("go.mod", data, nil)
		if err == nil {
			if mod.Module != nil {
				p.name = mod.Module.Mod.Path
			}
			for _, dep := range mod.Require {
				if !dep.Indirect {
					deps = append(deps, dep.Mod.Path)
				}
			}
		}
	case "Gemfile":
		// Read literal top-level gems and production groups only. Never
		// evaluate Ruby expressions or load additional files.
		skip := 0
		for raw := range strings.SplitSeq(string(data), "\n") {
			code, _, _ := strings.Cut(raw, "#")
			line := strings.TrimSpace(code)
			if strings.HasSuffix(line, " do") && (skip > 0 || (strings.HasPrefix(line, "group ") || strings.HasPrefix(line, "group(")) && !strings.Contains(line, ":production")) {
				skip++
				continue
			}
			if skip > 0 {
				if line == "end" {
					skip--
				}
				continue
			}
			if match := gemLine.FindStringSubmatch(line); match != nil {
				if (strings.Contains(line, "group:") || strings.Contains(line, "groups:") || strings.Contains(line, ":group =>") || strings.Contains(line, ":groups =>")) && !strings.Contains(line, ":production") {
					continue
				}
				deps = append(deps, match[1])
			}
		}
	case "mix.exs", "build.gradle":
		if name == "build.gradle" {
			p.launchers = gradleLaunchers(a, ctx, data)
		}
		re := map[string]*regexp.Regexp{"mix.exs": mixLine, "build.gradle": gradleLine}[name]
		for _, match := range re.FindAllSubmatch(data, -1) {
			deps = append(deps, string(match[1]))
		}
	case "requirements.txt":
		requirementLines(a, ctx, name, string(data), 0)
	case "pom.xml":
		var pom struct {
			Artifact     string `xml:"artifactId"`
			FinalName    string `xml:"build>finalName"`
			Dependencies []struct {
				Group string `xml:"groupId"`
				Scope string `xml:"scope"`
			} `xml:"dependencies>dependency"`
		}
		err = xml.Unmarshal(data, &pom)
		p.name = strings.TrimSpace(pom.Artifact)
		if pom.FinalName != "" {
			p.name = strings.TrimSuffix(strings.TrimSpace(pom.FinalName), "-${project.version}")
		}
		for _, dep := range pom.Dependencies {
			if dep.Scope != "test" {
				deps = append(deps, dep.Group)
			}
		}
	default:
		if !strings.HasSuffix(name, ".csproj") && !strings.HasSuffix(name, ".fsproj") {
			return nil
		}
		var net struct {
			SDK      string `xml:"Sdk,attr"`
			Assembly string `xml:"PropertyGroup>AssemblyName"`
			Packages []struct {
				Include string `xml:"Include,attr"`
			} `xml:"ItemGroup>PackageReference"`
		}
		err = xml.Unmarshal(data, &net)
		p.name = strings.TrimSpace(net.Assembly)
		if net.SDK == "Microsoft.NET.Sdk.Web" {
			deps = append(deps, "Microsoft.AspNetCore.App")
		}
		for _, pkg := range net.Packages {
			deps = append(deps, pkg.Include)
		}
	}
	if err != nil {
		a.partial("parse_error")
		return nil
	}
	p.deps = deps
	if record {
		recordDependencies(a, deps)
	}

	return &p
}

func recordDependencies(a *analysis, deps []string) {
	add(&a.Evidence, "manifest")
	slices.Sort(deps)
	for _, dep := range deps {
		declare(a, dep)
	}
}

// Gradle defaults to the distribution name. With explicitly named
// CreateStartScripts tasks, use only names matching a verified main class.
func gradleLaunchers(a *analysis, ctx scope, data []byte) []string {
	var launchers []string
	names := gradleName.FindAllSubmatch(data, 8)
	for _, m := range gradleMain.FindAllSubmatch(data, 8) {
		class := strings.ReplaceAll(string(m[1]), ".", "/")
		if !regularSource(a, ctx, "src/main/java/"+class+".java") {
			continue
		}
		if len(names) == 0 {
			return []string{""}
		}
		for _, name := range names {
			if string(name[1]) == path.Base(class) {
				add(&launchers, path.Base(class))
			}
		}
	}

	return launchers
}

func requirements(a *analysis, ctx scope, file string, depth int) {
	if depth > 2 || !a.step() {
		a.partial("limit")
		return
	}
	if data := a.files.read(ctx.root, absolute(ctx.dir, file), true); data != nil && a.consume(len(data)) {
		add(&a.Evidence, "manifest")
		requirementLines(a, ctx, file, string(data), depth)
	}
}

func requirementLines(a *analysis, ctx scope, file, body string, depth int) {
	for line := range strings.SplitSeq(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 2 && (fields[0] == "-r" || fields[0] == "--requirement") {
			requirements(a, ctx, path.Join(path.Dir(file), fields[1]), depth+1)
			continue
		}
		// Constraints pin versions without declaring additional dependencies.
		if m := packageName.FindStringSubmatch(line); m != nil {
			declare(a, strings.ToLower(m[1]))
		}
	}
}

func packageScript(a *analysis, ctx scope, id string, args []string) {
	if len(args) == 0 {
		return
	}
	if ctx.output != nil && id == "npm" && len(args) == 3 && args[0] == "run" && args[1] == "build" && (args[2] == "--ws" || args[2] == "--workspaces") {
		buildWorkspaces(a, ctx)
		return
	}
	if ctx.output != nil && id == "pnpm" && len(args) > 2 && args[0] == "exec" && args[1] == "vp" {
		workspaceBuild(ctx, "vp", args[2:])
		return
	}
	if ctx.output != nil && id == "pnpm" && (slices.Equal(args, []string{"-r", "build"}) || slices.Equal(args, []string{"-r", "run", "build"})) {
		workspaceBuild(ctx, id, args)
		return
	}
	// Bun accepts runtime flags before a file or "run". A preload is
	// not the application entrypoint.
	if id == "bun" {
		for len(args) > 0 && strings.HasPrefix(args[0], "-") {
			key, _, inline := strings.Cut(args[0], "=")
			if key != "--preload" && key != "-r" {
				break
			}
			args = args[1:]
			if !inline && len(args) > 0 {
				args = args[1:]
			}
		}
	}
	// Selectors may precede or follow a script name. Do not apply a
	// selector to the root manifest or parse flags passed to a script.
	var selected string
	var byName bool
	var rest []string
	for i := 0; i < len(args); i++ {
		key, value, inline := strings.Cut(args[i], "=")
		if key == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		switch key {
		case "--prefix", "--cwd", "--dir", "-C", "--workspace", "-w", "--filter", "-F":
			if !inline && i+1 < len(args) {
				i++
				value = args[i]
			}
			workspace := key == "--workspace" || key == "-w" || key == "--filter" || key == "-F"
			if workspace && !strings.HasPrefix(value, "./") && ctx.output != nil && literal(value) && !strings.Contains(value, "/") && value != ".." && value != "." {
				switch {
				case id == "pnpm" && (key == "--filter" || key == "-F"):
					byName = true
				case id == "npm" && (key == "--workspace" || key == "-w"):
					root := manifest(a, ctx, "package.json")
					workspace = root == nil || !slices.Contains(root.workspaces, value)
				}
			}
			if selected != "" || !literal(value) || (workspace && !byName && !strings.HasPrefix(value, "./")) {
				a.partial("dynamic_path")
				return
			}
			selected = value
		case "--smol":
			if id != "bun" {
				rest = append(rest, args[i])
			}
		case "--workspaces", "workspace", "-ws":
			a.partial("dynamic_path")
			return
		default:
			rest = append(rest, args[i])
		}
	}
	if selected != "" {
		ctx.dir = absolute(ctx.dir, selected)
	}
	args = rest
	if len(args) == 0 {
		return
	}
	p := parseManifest(a, ctx, "package.json", !byName)
	if byName {
		if p == nil || p.name != selected {
			a.partial("dynamic_path")
			return
		}
		// A matching name establishes the selected project.
		recordDependencies(a, p.deps)
		if args[0] == "deploy" {
			pnpmDeploy(ctx, args[1:])
			return
		}
	}
	lock := map[string]string{"npm": "package-lock.json", "pnpm": "pnpm-lock.yaml", "yarn": "yarn.lock", "bun": "bun.lock"}[id]
	if src, _ := a.files.resolve(ctx.root, absolute(ctx.dir, lock)); src != "" {
		if info := a.files.info(src); info != nil && info.Mode().IsRegular() {
			add(&a.Evidence, "lockfile")
			add(&a.Flags, "lockfile")
		}
	}

	if args[0] == "exec" || args[0] == "dlx" {
		args = args[1:]
		if len(args) > 0 && args[0] == "--" {
			args = args[1:]
		}
		command(a, ctx, args)

		return
	}
	shorthand := args[0] != "run" && args[0] != "run-script"
	if !shorthand {
		args = args[1:]
	} else if id == "npm" && args[0] != "start" && args[0] != "test" {
		return
	}
	if len(args) == 0 {
		return
	}
	key := args[0]
	if p == nil || p.scripts[key] == "" {
		if shorthand && (id == "pnpm" || id == "yarn") && ctx.output != nil && (key == "nx" || key == "turbo" || key == "tsup" || key == "tsdown" || key == "esbuild") {
			compile(a, ctx, key, args[1:])
			return
		}
		if shorthand && (id == "pnpm" || id == "yarn") && key == "prisma" && p != nil {
			command(a, ctx, args)
			return
		}
		if id == "bun" && ctx.phase == "startup" && path.Ext(key) == "" {
			_, kind := a.files.resolve(ctx.root, absolute(ctx.dir, key))
			if kind == "typescript" || kind == "ts-bundle" {
				runtimeCommand(a, ctx, id, args)
				return
			}
		}
		if id == "bun" && ctx.phase == "startup" && slices.Contains([]string{".ts", ".tsx", ".js", ".jsx", ".mjs", ".mts", ".cts"}, path.Ext(key)) {
			runtimeCommand(a, ctx, id, args)
			return
		}
		if id == "npm" || key == "start" || key == "build" {
			a.partial("missing_file")
		}

		return
	}
	if ctx.output != nil && key == "build" && p.typed && typeScriptFile(p.main) && path.Clean(p.main) == "src/index.ts" && typedEntry(a, ctx, "src/index") {
		// A custom build script can hide its compiler. Only connect
		// the package's typed main to the corresponding emitted file.
		for _, scriptName := range []string{"start", "start:prod"} {
			launch := strings.Fields(p.scripts[scriptName])
			if launchesIndex(launch) {
				markBundle(ctx, "dist/index.js")
				break
			}
		}
	}
	if !descend(a, &ctx, ctx.dir+"/package.json:"+key) {
		return
	}
	if ctx.phase == "startup" {
		add(&a.Evidence, "package_start")
	}
	if id == "npm" {
		for _, hook := range []string{"pre" + key, key, "post" + key} {
			if body := p.scripts[hook]; body != "" {
				script(a, ctx, body, nil)
			}
		}

		return
	}
	script(a, ctx, p.scripts[key], nil)
}
