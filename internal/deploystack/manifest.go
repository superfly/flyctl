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
	name    string
	scripts map[string]string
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
	gradleLine  = regexp.MustCompile(`(?m)^\s*(?:implementation|api|runtimeOnly)[ (]+['"]([^:]+):`)
	packageName = regexp.MustCompile(`^([a-zA-Z0-9_.-]+)(?:$|[\[;~!=<> ])`)
)

func manifest(a *analysis, ctx scope, name string) *project {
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
			Scripts      map[string]string
			Dependencies map[string]any
		}
		if name == "composer.json" {
			// Composer scripts may also be arrays. Only read require.
			var php struct{ Require map[string]any }
			err = json.Unmarshal(data, &php)
			deps = slices.Collect(maps.Keys(php.Require))
		} else {
			err = json.Unmarshal(data, &pkg)
			p.scripts = pkg.Scripts
			deps = slices.Collect(maps.Keys(pkg.Dependencies))
		}
	case "pyproject.toml", "Pipfile", "Cargo.toml":
		var doc struct {
			Package struct {
				Name string `toml:"name"`
			} `toml:"package"`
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
			for _, dep := range mod.Require {
				if !dep.Indirect {
					deps = append(deps, dep.Mod.Path)
				}
			}
		}
	case "Gemfile", "mix.exs", "build.gradle":
		re := map[string]*regexp.Regexp{"Gemfile": gemLine, "mix.exs": mixLine, "build.gradle": gradleLine}[name]
		for _, match := range re.FindAllSubmatch(data, -1) {
			deps = append(deps, string(match[1]))
		}
	case "requirements.txt":
		requirementLines(a, ctx, name, string(data), 0)
	case "pom.xml":
		var pom struct {
			Dependencies []struct {
				Group string `xml:"groupId"`
				Scope string `xml:"scope"`
			} `xml:"dependencies>dependency"`
		}
		err = xml.Unmarshal(data, &pom)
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
			Packages []struct {
				Include string `xml:"Include,attr"`
			} `xml:"ItemGroup>PackageReference"`
		}
		err = xml.Unmarshal(data, &net)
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
	add(&a.Evidence, "manifest")
	slices.Sort(deps)
	for _, dep := range deps {
		declare(a, dep)
	}

	return &p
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
	if len(args) > 1 && (args[0] == "--prefix" || args[0] == "--cwd" || args[0] == "--dir") {
		ctx.dir = absolute(ctx.dir, args[1])
		args = args[2:]
	}
	if len(args) == 0 {
		return
	}
	// A literal path selector needs no workspace enumeration. Package names
	// alone would require a scan and are deliberately left unresolved.
	if args[0] == "--workspace" || args[0] == "-w" || args[0] == "--filter" {
		if len(args) < 3 || !strings.HasPrefix(args[1], "./") {
			a.partial("dynamic_path")
			return
		}
		ctx.dir = absolute(ctx.dir, args[1])
		args = args[2:]
	} else if strings.HasPrefix(args[0], "--workspace") || args[0] == "workspace" {
		a.partial("dynamic_path")
		return
	}
	p := manifest(a, ctx, "package.json")
	lock := map[string]string{"npm": "package-lock.json", "pnpm": "pnpm-lock.yaml", "yarn": "yarn.lock", "bun": "bun.lock"}[id]
	if src, _ := a.files.resolve(ctx.root, absolute(ctx.dir, lock)); src != "" {
		if info := a.files.info(src); info != nil && info.Mode().IsRegular() {
			add(&a.Evidence, "lockfile")
			add(&a.Flags, "lockfile")
		}
	}
	if id == "bun" && strings.HasSuffix(args[0], ".ts") && ctx.phase == "startup" {
		a.infer("typescript", "bun", 3)
	}
	if args[0] == "exec" || args[0] == "dlx" {
		command(a, ctx, args[1:])
		return
	}
	if args[0] == "run" || args[0] == "run-script" {
		args = args[1:]
	} else if id == "npm" && args[0] != "start" && args[0] != "test" {
		return
	}
	if len(args) == 0 {
		return
	}
	key := args[0]
	if p == nil || p.scripts[key] == "" {
		if id == "npm" || key == "start" || key == "build" {
			a.partial("missing_file")
		}
		return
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
