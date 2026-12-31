package deploystack

import (
	"encoding/json"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/tailscale/hujson"
)

// The catalog is shared by package declarations, installer arguments and
// commands. Only a positive match can add a tool ID to the result.
var tools = strings.Fields("apt apk dnf yum pacman pip pipenv poetry uv npm npx pnpm yarn bun deno corepack bundler gem composer cargo go mix hex rebar3 maven gradle dotnet gcc clang make cmake rustc node python ruby php java sh bash tini curl wget git openssl ca-certificates ffmpeg imagemagick chromium playwright puppeteer nginx caddy apache puma unicorn gunicorn uvicorn prisma sidekiq celery redis postgres sqlite pandas numpy torch tensorflow cuda")

func toolID(name string) string {
	switch name {
	case "apt-get":
		return "apt"
	case "python3":
		return "python"
	case "pip3":
		return "pip"
	case "bundle":
		return "bundler"
	case "mvn", "mvnw":
		return "maven"
	case "gradlew":
		return "gradle"
	case "nodejs":
		return "node"
	case "httpd", "apache2":
		return "apache"
	case "chromium-browser":
		return "chromium"
	case "sqlite3":
		return "sqlite"
	case "@prisma/client":
		return "prisma"
	}
	if slices.Contains(tools, name) {
		return name
	}

	return ""
}

func baseImage(a *analysis, ref string) {
	image, _, _ := strings.Cut(ref, "@")
	name, tag, _ := strings.Cut(path.Base(image), ":")
	for _, family := range []string{"alpine", "debian", "ubuntu", "fedora", "centos", "amazonlinux", "busybox", "scratch"} {
		if name == family || (family == "alpine" && strings.Contains(tag, "alpine")) {
			a.Base = family
			break
		}
	}
	if strings.Contains(image, "/distroless/") {
		a.Base = "distroless"
	}
	switch name {
	case "node", "bun", "deno":
		a.infer("javascript", name, 1)
	case "python", "ruby", "php":
		a.infer(name, name, 1)
	case "golang":
		a.infer("go", "native", 1)
	case "rust":
		a.infer("rust", "native", 1)
	case "elixir":
		a.infer("elixir", "beam", 1)
	case "openjdk", "eclipse-temurin", "amazoncorretto":
		a.Runtime = "jvm"
	case "aspnet", "runtime", "sdk":
		if strings.Contains(image, "/dotnet/") {
			a.Runtime = "dotnet"
		}
	case "nginx", "caddy", "httpd":
		if a.Workload == "" {
			a.Workload = "proxy"
		}
	}
	if a.Base != "" || a.Runtime != "unknown" || a.Workload != "" {
		add(&a.Evidence, "base_image")
	}
	if a.Runtime != "unknown" && a.Runtime != "native" {
		major, _, _ := strings.Cut(tag, ".")
		major, _, _ = strings.Cut(major, "-")
		if n, err := strconv.ParseUint(major, 10, 8); err == nil {
			a.Major = uint8(n)
		}
	}
}

var executableDirs = []string{"/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin", "/sbin", "/bin"}

func command(a *analysis, ctx scope, argv []string) {
	if len(argv) == 0 || !a.step() {
		return
	}
	if len(argv) > 256 {
		a.partial("limit")
		return
	}
	for len(argv) > 0 {
		name := path.Base(argv[0])
		if name != "exec" && name != "env" && name != "tini" && name != "command" {
			break
		}
		if name == "tini" {
			a.observe(tool{"tini", ctx.phase, "invoke", ctx.conditional})
		}
		argv = argv[1:]
		for len(argv) > 0 && (argv[0] == "--" || name == "env" && strings.Contains(argv[0], "=") || name == "tini" && slices.Contains([]string{"-g", "-s", "-v"}, argv[0])) {
			argv = argv[1:]
		}
	}
	if len(argv) == 0 {
		return
	}
	exe, args := argv[0], argv[1:]
	if exe == "[" || exe == ":" {
		return
	}
	if !literal(exe) || exe == "eval" || strings.HasPrefix(exe, "-") {
		a.partial("dynamic_command")
		return
	}
	name := path.Base(exe)
	id := toolID(name)
	if id != "" {
		action := "invoke"
		if ctx.phase == "startup" {
			action = "start"
		}
		if (id == "prisma" || id == "mix") && (slices.Contains(args, "migrate") || slices.Contains(args, "ecto.migrate")) {
			action = "migrate"
		}
		a.observe(tool{id, ctx.phase, action, ctx.conditional})
	}
	if shellName(name) {
		for i := 0; i < len(args); i++ {
			arg := args[i]
			if arg == "--" {
				if i+1 < len(args) {
					follow(a, ctx, args[i+1], args[i+2:], true)
				}
				return
			}
			if strings.HasPrefix(arg, "-") || strings.HasPrefix(arg, "+") {
				if !strings.HasPrefix(arg, "--") && (strings.HasSuffix(arg, "o") || strings.HasSuffix(arg, "O")) || arg == "--rcfile" || arg == "--init-file" {
					i++
				}
				if strings.HasPrefix(arg, "--") || !strings.Contains(arg, "c") {
					continue
				}
				if i+1 >= len(args) || strings.Contains(args[i+1], dynamic) {
					a.partial("dynamic_command")
					return
				}
				inner := args[i+1]
				if ctx.depth > 0 && !descend(a, &ctx, "sh:"+inner) {
					return
				}
				script(a, ctx, inner, args[min(i+3, len(args)):])

				return
			}
			follow(a, ctx, arg, args[i+1:], true)

			return
		}

		return
	}
	switch name {
	case ".", "source":
		if len(args) > 0 {
			follow(a, ctx, args[0], args[1:], true)
		}
		return
	case "npx", "bundle", "uv", "poetry", "pipenv", "corepack":
		if name == "npx" || name == "corepack" || len(args) > 0 && (args[0] == "exec" || args[0] == "run" || name == "uv" && args[0] == "pip") {
			if name != "npx" && name != "corepack" && args[0] != "pip" {
				args = args[1:]
			}
			for len(args) > 0 && (args[0] == "--" || name == "npx" && (args[0] == "-y" || args[0] == "--yes") || name == "uv" && slices.Contains([]string{"--no-dev", "--frozen", "--locked", "--no-sync"}, args[0])) {
				args = args[1:]
			}
			command(a, ctx, args)

			return
		}
	case "python", "python3":
		if len(args) > 1 && args[0] == "-m" {
			command(a, ctx, args[1:])
		}
	}
	install(a, ctx, id, args)
	if ctx.output != nil {
		compile(a, ctx, name, args)
	}
	if id == "npm" || id == "bun" || id == "yarn" || id == "pnpm" {
		packageScript(a, ctx, id, args)
		return
	}
	if ctx.phase == "startup" {
		if runtimeCommand(a, ctx, name, args) {
			return
		}
		if strings.HasSuffix(exe, ".wasm") {
			a.infer("unknown", "wasm", 2)
			return
		}
		// Bare names are searched on the conventional Unix executable
		// path. Only a linked compiler output supplies language evidence.
		var compiled string
		if strings.Contains(exe, "/") {
			_, compiled = a.files.resolve(ctx.root, absolute(ctx.dir, exe))
		} else if id == "" {
			for _, dir := range executableDirs {
				src, kind := a.files.resolve(ctx.root, path.Join(dir, exe))
				if src != "" || kind != "" {
					compiled = kind
					exe = path.Join(dir, exe)
					break
				}
			}
		}
		if compiled == "go" || compiled == "rust" {
			add(&a.Evidence, "compile_output")
			a.infer(compiled, "native", 3)
			return
		}
	}
	if id == "" && (strings.Contains(exe, "/") || ctx.phase != "startup" && strings.HasSuffix(exe, ".sh")) {
		follow(a, ctx, exe, args, false)
	}
}

func runtimeCommand(a *analysis, ctx scope, name string, args []string) bool {
	switch name {
	case "node", "nodejs", "deno", "bun":
		runtime := toolID(name)
		manifest(a, ctx, "package.json")
		if len(args) > 0 && args[0] == "run" && (name == "deno" || name == "bun") {
			args = args[1:]
		}
		for len(args) > 0 && strings.HasPrefix(args[0], "-") {
			flag := args[0]
			args = args[1:]
			switch flag {
			case "-e", "--eval", "-p", "--print":
				args = nil
			case "-r", "--require", "--loader", "--import", "--config", "--env-file":
				if len(args) > 0 {
					args = args[1:]
				}
			}
			if flag == "--" {
				break
			}
		}
		if len(args) > 0 {
			_, compiled := a.files.resolve(ctx.root, absolute(ctx.dir, args[0]))
			if compiled == "typescript" || strings.HasSuffix(args[0], ".ts") || strings.HasSuffix(args[0], ".tsx") {
				a.infer("typescript", runtime, 3)
				if compiled == "typescript" {
					add(&a.Evidence, "ts_compile_output")
				}
				return true
			}
		}
		a.infer("javascript", runtime, 2)
	case "python", "python3", "gunicorn", "uvicorn", "flask", "celery":
		strength := 2
		for _, file := range []string{"pyproject.toml", "requirements.txt", "Pipfile"} {
			if manifest(a, ctx, file) != nil {
				strength = 3
				break
			}
		}
		a.infer("python", "python", strength)
	case "ruby", "rails", "puma", "unicorn", "sidekiq", "rake":
		manifest(a, ctx, "Gemfile")
		a.infer("ruby", "ruby", 2)
	case "php", "php-fpm":
		manifest(a, ctx, "composer.json")
		a.infer("php", "php", 2)
	case "mix", "elixir":
		manifest(a, ctx, "mix.exs")
		a.infer("elixir", "beam", 2)
	case "go":
		a.infer("go", "native", 2)
	case "cargo":
		a.infer("rust", "native", 2)
	case "java":
		a.infer("unknown", "jvm", 2)
	case "dotnet":
		a.infer("unknown", "dotnet", 2)
	default:
		return false
	}

	return true
}

type compilerOptions struct {
	OutDir string
	NoEmit *bool
}

// Only follow literal relative extends files, keeping each inherited
// output directory relative to the configuration that declared it.
func tsOptions(a *analysis, ctx scope, name string, depth int) (compilerOptions, bool) {
	var cfg struct {
		Extends         string
		CompilerOptions compilerOptions
	}
	if depth > 2 {
		a.partial("limit")
		return compilerOptions{}, false
	}
	b := a.files.read(ctx.root, name, true)
	if b == nil || !a.consume(len(b)) {
		return compilerOptions{}, false
	}
	standard, err := hujson.Standardize(b)
	if err != nil || json.Unmarshal(standard, &cfg) != nil {
		a.partial("parse_error")
		return compilerOptions{}, false
	}
	opts := cfg.CompilerOptions
	dir := path.Dir(name)
	if opts.OutDir != "" {
		opts.OutDir = absolute(dir, opts.OutDir)
	}
	if cfg.Extends != "" {
		if !strings.HasPrefix(cfg.Extends, "./") && !strings.HasPrefix(cfg.Extends, "../") {
			a.partial("external_input")
			return compilerOptions{}, false
		}
		if !strings.HasSuffix(cfg.Extends, ".json") {
			cfg.Extends += ".json"
		}
		parent, ok := tsOptions(a, ctx, absolute(dir, cfg.Extends), depth+1)
		if !ok {
			return compilerOptions{}, false
		}
		if opts.NoEmit == nil {
			opts.NoEmit = parent.NoEmit
		}
		if opts.OutDir == "" {
			opts.OutDir = parent.OutDir
		}
	}

	return opts, true
}

func compile(a *analysis, ctx scope, name string, args []string) {
	var file, lang string
	switch name {
	case "go":
		if len(args) == 0 || args[0] != "build" {
			return
		}
		manifest(a, ctx, "go.mod")
		lang = "go"
		for i, v := range args {
			if v == "-o" && i+1 < len(args) {
				file = args[i+1]
				break
			}
			if strings.HasPrefix(v, "-o=") {
				file = v[3:]
				break
			}
		}
	case "cargo":
		if len(args) == 0 || args[0] != "build" {
			return
		}
		m := manifest(a, ctx, "Cargo.toml")
		if m == nil || m.name == "" || strings.Contains(m.name, "/") {
			return
		}
		profile := "debug"
		if slices.Contains(args, "--release") {
			profile = "release"
		}
		lang, file = "rust", path.Join("target", profile, m.name)
	case "tsc", "nest":
		if name == "nest" && !slices.Contains(args, "build") {
			return
		}
		if slices.Contains(args, "--noEmit") {
			return
		}
		project := "tsconfig.json"
		for i, v := range args {
			if (v == "-p" || v == "--project") && i+1 < len(args) {
				project = args[i+1]
				break
			}
			if strings.HasPrefix(v, "--project=") {
				project = strings.TrimPrefix(v, "--project=")
				break
			}
		}
		if !strings.HasSuffix(project, ".json") {
			project = path.Join(project, "tsconfig.json")
		}
		ts, ok := tsOptions(a, ctx, absolute(ctx.dir, project), 0)
		if !ok || ts.NoEmit != nil && *ts.NoEmit {
			return
		}
		lang, file = "typescript", ts.OutDir
		if name == "nest" && file == "" {
			file = "dist"
		}
		for i, v := range args {
			if v == "--outDir" && i+1 < len(args) {
				file = args[i+1]
				break
			}
		}
	case "dotnet":
		for _, v := range args {
			if strings.HasSuffix(v, ".csproj") || strings.HasSuffix(v, ".fsproj") {
				manifest(a, ctx, v)
			}
		}
	case "mvn", "mvnw":
		manifest(a, ctx, "pom.xml")
	case "gradle", "gradlew":
		manifest(a, ctx, "build.gradle")
	case "mix":
		manifest(a, ctx, "mix.exs")
	case "bundle":
		manifest(a, ctx, "Gemfile")
	case "composer":
		manifest(a, ctx, "composer.json")
	case "poetry", "uv":
		manifest(a, ctx, "pyproject.toml")
	case "pipenv":
		manifest(a, ctx, "Pipfile")
	}
	if file != "" && lang != "" {
		if dst := absolute(ctx.dir, file); dst != "" {
			ctx.output.root = &layer{prev: ctx.output.root, dst: dst, compiled: lang}
		}
	}
}

func install(a *analysis, ctx scope, id string, args []string) {
	var verbs []string
	switch id {
	case "apt", "dnf", "yum", "pip", "gem", "cargo", "bundler", "composer", "pipenv", "poetry":
		verbs = []string{"install"}
	case "apk", "yarn", "pnpm", "bun":
		verbs = []string{"add"}
	case "npm":
		verbs = []string{"i", "install", "add"}
	case "pacman":
		verbs = []string{"-S", "-Sy", "-Syu"}
	default:
		return
	}
	for len(args) > 0 && !slices.Contains(verbs, args[0]) {
		if !strings.HasPrefix(args[0], "-") {
			return
		}
		args = args[1:]
	}
	if len(args) == 0 {
		return
	}
	for args = args[1:]; len(args) > 0; args = args[1:] {
		arg := args[0]
		if id == "pip" && (arg == "-r" || arg == "--requirement") && len(args) > 1 {
			args = args[1:]
			requirements(a, ctx, args[0], 0)
			continue
		}
		if strings.HasPrefix(arg, "-") {
			if len(args) > 1 && slices.Contains([]string{"-t", "-o", "-c", "--constraint", "--index-url", "--extra-index-url", "--prefix", "--registry", "--from", "--root", "--target"}, arg) {
				args = args[1:]
			}
			continue
		}
		if i := strings.IndexAny(arg, "=<>!~["); i >= 0 {
			arg = arg[:i]
		}
		if i := strings.LastIndexByte(arg, '@'); i > 0 {
			arg = arg[:i]
		}
		if key := toolID(arg); key != "" {
			a.observe(tool{key, ctx.phase, "install_requested", ctx.conditional})
		}
	}
}
