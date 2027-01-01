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
	case "xx-go":
		return "go"
	case "xx-cargo":
		return "cargo"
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
		a.Runtime = name
	case "frankenphp":
		if officialBase(image, "dunglas/frankenphp") {
			a.infer("php", "php", 1)
			// The leading version belongs to FrankenPHP, not PHP.
			tag = ""
		}
	case "python", "ruby", "php":
		a.infer(name, name, 1)
	case "golang":
		a.infer("go", "native", 1)
	case "rust":
		a.infer("rust", "native", 1)
	case "elixir":
		a.infer("elixir", "beam", 1)
	case "openjdk", "eclipse-temurin", "amazoncorretto", "tomcat", "liberica-runtime-container", "zulu-openjdk":
		a.Runtime = "jvm"
		if name == "liberica-runtime-container" {
			tag = strings.TrimPrefix(strings.TrimPrefix(tag, "jre-"), "jdk-")
		}
		if name == "tomcat" {
			parts := strings.Split(tag, "-")
			tag = ""
			for _, token := range parts {
				if strings.HasPrefix(token, "jdk") || strings.HasPrefix(token, "jre") {
					tag = token[3:]
					break
				}
			}
		}
	case "aspnet", "runtime", "sdk", "runtime-deps":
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

// Stop at the first operand. A later -- may belong to the child command.
func privilegedCommand(wrapper string, args []string) []string {
	for len(args) > 0 {
		key, _, inline := strings.Cut(args[0], "=")
		if key == "--" {
			return args[1:]
		}
		if !strings.HasPrefix(key, "-") {
			return args
		}
		args = args[1:]
		switch {
		case wrapper == "sudo" && slices.Contains([]string{"-E", "-H", "-n"}, key):
		case wrapper == "setpriv" && slices.Contains([]string{"--clear-groups", "--keep-groups", "--init-groups", "--no-new-privs"}, key):
		case wrapper == "sudo" && (key == "-u" || key == "-g") || wrapper == "setpriv" && (key == "--reuid" || key == "--regid"):
			if !inline && len(args) > 0 {
				args = args[1:]
			}
		default:
			return nil
		}
	}

	return nil
}

func command(a *analysis, ctx scope, argv []string) {
	if len(argv) == 0 || !a.step() {
		return
	}
	if len(argv) > 256 {
		a.partial("limit")
		return
	}
unwrap:
	for len(argv) > 0 {
		name := path.Base(argv[0])
		switch name {
		case "su-exec", "gosu":
			if len(argv) < 3 || strings.HasPrefix(argv[1], "-") {
				return
			}
			argv = argv[2:]
			continue
		case "setpriv", "sudo":
			argv = privilegedCommand(name, argv[1:])

			continue
		case "exec", "env", "cross-env", "tini", "dumb-init", "command":
		default:
			break unwrap
		}
		if name == "tini" {
			a.observe(tool{"tini", ctx.phase, "invoke", ctx.conditional})
		}
		argv = argv[1:]
		for len(argv) > 0 && (argv[0] == "--" || (name == "env" || name == "cross-env") && strings.Contains(argv[0], "=") || name == "tini" && slices.Contains([]string{"-g", "-s", "-v"}, argv[0])) {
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
	case "concurrently":
		if ctx.phase == "startup" {
			concurrentScripts(a, ctx, args)
		}
		return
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
	// Bun's built-in compiler takes precedence over a package script
	// named build. Only "bun run build" invokes that script.
	if id == "bun" && len(args) > 0 && (args[0] == "build" || args[0] == "compile") {
		return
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
		} else if id == "" && !slices.Contains([]string{"echo", "printf", "test", "true", "false", "export", "unset", "set", "shift", "read", "wait", "trap", "umask", "local", "ulimit", "pwd"}, name) {
			for _, dir := range executableDirs {
				src, kind := a.files.resolve(ctx.root, path.Join(dir, exe))
				if src != "" || kind != "" && kind != "generated" {
					compiled = kind
					exe = path.Join(dir, exe)
					break
				}
			}
		}
		if compiled == "bun-executable" {
			add(&a.Evidence, "ts_compile_output")
			a.infer("typescript", "bun", 3)
			return
		}
		if compiled == "ts-bundle" && a.base.Runtime == "node" && strings.HasSuffix(exe, ".mjs") {
			add(&a.Evidence, "ts_compile_output")
			a.infer("typescript", "node", 2)
			return
		}
		if inferExecutable(a, compiled) {
			return
		}
	}
	if id == "" && (strings.Contains(exe, "/") || ctx.phase != "startup" && strings.HasSuffix(exe, ".sh")) {
		follow(a, ctx, exe, args, false)
	}
}

// Only internal artifact types with a known runtime can determine
// the language of a directly executed binary.
func inferExecutable(a *analysis, compiled string) bool {
	switch compiled {
	case "java":
		a.infer("java", "jvm", 2)
	case "cross-rust":
		a.infer("rust", "native", 2)
	case "elixir":
		a.infer("elixir", "beam", 2)
	case "csharp", "fsharp":
		a.infer(compiled, "dotnet", 3)
	case "go", "rust":
		a.infer(compiled, "native", 3)
	default:
		return false
	}
	add(&a.Evidence, "compile_output")

	return true
}

func runtimeCommand(a *analysis, ctx scope, name string, args []string) bool {
	switch name {
	case "supervisord", "s6-svscan":
		services(a, ctx, name, args)
	case "firebase":
		if len(args) == 0 || args[0] != "emulators:start" || slices.ContainsFunc(args, func(arg string) bool {
			return strings.HasPrefix(arg, "--only") || strings.HasPrefix(arg, "--except") || strings.HasPrefix(arg, "--config") || arg == "-c"
		}) || !firebaseFunctions(a, ctx) {
			return false
		}
		a.infer("typescript", "node", 2)
		add(&a.Evidence, "ts_compile_output")
	case "pm2":
		if len(args) < 2 || args[0] != "start" || !pm2TypeScript(a, ctx, args[1]) {
			return false
		}
		a.infer("typescript", "node", 2)
		add(&a.Evidence, "ts_compile_output")
	case "tsx", "ts-node", "ts-node-esm":
		for len(args) > 0 && strings.HasPrefix(args[0], "-") {
			key, _, inline := strings.Cut(args[0], "=")
			args = args[1:]
			switch key {
			case "--env-file", "--tsconfig", "-r", "--require", "-P", "--project", "--import":
				if !inline && len(args) > 0 {
					args = args[1:]
				}
			case "--transpile-only", "--transpileOnly", "-T", "--esm":
			default:
				return false
			}
		}
		if name == "tsx" && len(args) != 0 && path.Clean(args[0]) == "server.js" && customNextServer(a, ctx) {
			// A custom JS launcher can front a typed Next app.
			a.infer("typescript", "node", 1)
			return true
		}
		if len(args) == 0 || !typeScriptFile(args[0]) {
			return false
		}
		a.infer("typescript", "node", 3)
	case "next":
		if len(args) == 0 || args[0] != "start" {
			return false
		}
		for args = args[1:]; len(args) > 0; args = args[1:] {
			key, _, inline := strings.Cut(args[0], "=")
			if !slices.Contains([]string{"-p", "--port", "-H", "--hostname", "--keepAliveTimeout"}, key) {
				return false
			}
			if !inline && len(args) > 1 {
				args = args[1:]
			}
		}
		rt := "node"
		if a.base.Runtime == "bun" {
			rt = "bun"
		}
		inferNext(a, nextLanguage(a, ctx, false), rt)
	case "node", "nodejs", "deno", "bun":
		runtime := toolID(name)
		if name == "deno" && len(args) > 0 && args[0] == "task" {
			if denoTask(a, ctx, args[1:]) {
				a.infer("typescript", "deno", 3)
			} else {
				a.infer("unknown", "deno", 2)
			}

			return true
		}
		p := manifest(a, ctx, "package.json")
		if len(args) > 0 && args[0] == "run" && (name == "deno" || name == "bun") {
			args = args[1:]
		}
		for len(args) > 0 && strings.HasPrefix(args[0], "-") {
			flag := args[0]
			args = args[1:]
			switch flag {
			case "--run":
				if runtime == "node" {
					if len(args) > 0 && p != nil && p.scripts[args[0]] != "" && descend(a, &ctx, ctx.dir+"/package.json:"+args[0]) {
						add(&a.Evidence, "package_start")
						script(a, ctx, p.scripts[args[0]], nil)
					} else {
						a.infer("unknown", runtime, 2)
					}

					return true
				}
			case "-e", "--eval", "-p", "--print":
				// Inline snippets are often startup checks or helpers.
				a.infer("unknown", runtime, 2)
				return true
			case "-r", "--require", "--loader", "--import", "--config", "--env-file", "--preload":
				if len(args) > 0 {
					args = args[1:]
				}
			}
			if flag == "--" {
				break
			}
		}
		if len(args) > 0 {
			entry := args[0]
			if entry == "." && runtime == "node" && p != nil && literal(p.main) {
				entry = p.main
			}
			src, compiled := a.files.resolve(ctx.root, absolute(ctx.dir, entry))
			if lang, next := strings.CutPrefix(compiled, "next:"); next {
				if lang == "typescript" {
					add(&a.Evidence, "ts_compile_output")
				}
				inferNext(a, lang, runtime)
				return true
			}
			if runtime == "node" && len(args) >= 4 && args[1] == "--" && path.Base(args[2]) == "node" {
				// A JS bootstrap can wrap a generated Next.js server. Only
				// use the nested command as a hint for a verified build.
				_, inner := a.files.resolve(ctx.root, absolute(ctx.dir, args[3]))
				if lang, ok := strings.CutPrefix(inner, "next:"); ok {
					a.infer(lang, runtime, 1)
					return true
				}
			}
			if compiled == "javascript" {
				a.infer("javascript", runtime, 2)
				return true
			}
			if compiled == "ts-bundle" {
				add(&a.Evidence, "ts_compile_output")
				a.infer("typescript", runtime, 2)
				return true
			}
			if compiled == "typescript" || typeScriptFile(entry) || name == "deno" && denoURL(entry) {
				a.infer("typescript", runtime, 3)
				if compiled == "typescript" {
					add(&a.Evidence, "ts_compile_output")
				}
				return true
			}
			if p != nil && p.svelte && path.Clean(entry) == "build/index.js" {
				js, ts := regularSource(a, ctx, "src/hooks.server.js"), regularSource(a, ctx, "src/hooks.server.ts")
				if js != ts {
					lang := "javascript"
					if ts {
						lang = "typescript"
					}
					a.infer(lang, runtime, 2)

					return true
				}
			}
			// A generated JS filename alone only proves the runtime.
			if src == "" && (compiled == "generated" || generatedPath(entry) || !literal(entry) || entry == ".") {
				a.infer("unknown", runtime, 2)
				return true
			}
		}
		a.infer("javascript", runtime, 2)
	case "python", "python3", "gunicorn", "uvicorn", "flask", "celery", "uwsgi_python3":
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
	case "php", "php-fpm", "frankenphp":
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
		if jar := option(args, "-jar"); strings.HasSuffix(jar, ".jar") {
			_, kind := a.files.resolve(ctx.root, absolute(ctx.dir, jar))
			if lang, ok := strings.CutPrefix(kind, "jar:"); ok && slices.Contains([]string{"java", "kotlin", "scala"}, lang) {
				add(&a.Evidence, "compile_output")
				a.infer(lang, "jvm", 2)
				return true
			}
		}
		a.infer("unknown", "jvm", 2)
	case "dotnet":
		if len(args) > 0 && strings.HasSuffix(args[0], ".dll") {
			_, lang := a.files.resolve(ctx.root, absolute(ctx.dir, args[0]))
			if lang == "csharp" || lang == "fsharp" {
				return inferExecutable(a, lang)
			}
		}
		a.infer("unknown", "dotnet", 2)
	default:
		return false
	}

	return true
}

type compilerOptions struct {
	OutDir, RootDir string
	NoEmit, AllowJs *bool
	inferred        bool
}

// Only follow literal relative extends files, keeping each inherited
// output directory relative to the configuration that declared it.
func tsOptions(a *analysis, ctx scope, name string, depth int) (compilerOptions, bool) {
	var cfg struct {
		Extends         string
		Include         []string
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
	if opts.RootDir != "" {
		opts.RootDir = absolute(dir, opts.RootDir)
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
		if opts.AllowJs == nil {
			opts.AllowJs = parent.AllowJs
		}
		if opts.RootDir == "" {
			opts.RootDir = parent.RootDir
		}
		if opts.NoEmit == nil {
			opts.NoEmit = parent.NoEmit
		}
		if opts.OutDir == "" {
			opts.OutDir = parent.OutDir
		}
	}

	// For conventional source trees, use the include as a hint.
	// It does not guarantee that JavaScript inputs are part of the build.
	if depth == 0 && opts.RootDir == "" {
		opts.inferred = true
		opts.RootDir = dir
		if len(cfg.Include) == 1 {
			glob := path.Clean(cfg.Include[0])
			if glob == "src" || strings.HasPrefix(glob, "src/*") {
				opts.RootDir = path.Join(dir, "src")
			}
		}
	}

	return opts, true
}

func compile(a *analysis, ctx scope, name string, args []string) {
	var file, lang string
	switch name {
	case "go", "xx-go":
		if len(args) > 0 && args[0] == "build" {
			lang, file = "go", goOutput(a, ctx, args[1:])
		}
		if len(args) > 0 && args[0] == "install" && name == "go" && (officialBase(ctx.output.base, "golang") || officialBase(ctx.output.base, "library/golang")) && !ctx.output.env["GOBIN"] && !ctx.output.env["GOPATH"] {
			if bin := goOutput(a, ctx, args[1:]); bin != "" && path.Base(bin) == bin {
				lang, file = "go", path.Join("/go/bin", bin)
			}
		}
	case "mkdir":
		for _, arg := range args {
			if arg == "-p" {
				continue
			}
			if strings.HasPrefix(arg, "-") {
				break
			}
			if !a.step() {
				return
			}
			if dst := absolute(ctx.dir, arg); dst != "" {
				ctx.output.created = append(ctx.output.created, dst)
			}
		}
	case "make":
		makeTarget(a, ctx, args)
	case "cp", "mv":
		moveArtifact(a, ctx, name, args)
	case "cargo", "xx-cargo":
		if len(args) > 1 && args[0] == "chef" {
			cargoChef(a, ctx, args[1:])
			return
		}
		if len(args) > 0 && args[0] == "auditable" {
			args = args[1:]
		}
		if len(args) > 0 && (args[0] == "build" || args[0] == "zigbuild") {
			cargoOutputs(a, ctx, args[1:], name == "xx-cargo")
		}
	case "vite":
		if slices.Equal(args, []string{"build"}) {
			svelteBuild(a, ctx)
		}
	case "bun":
		bunBuild(a, ctx, args)
	case "run-s":
		p := manifest(a, ctx, "package.json")
		for _, key := range args {
			if p == nil || !literal(key) || strings.HasPrefix(key, "-") || p.scripts[key] == "" || !a.step() {
				return
			}
			sub := ctx
			if descend(a, &sub, ctx.dir+"/package.json:"+key) {
				script(a, sub, p.scripts[key], nil)
			}
		}
	case "nuxt", "nuxi", "ng":
		if len(args) > 0 && args[0] == "build" {
			serverBundle(a, ctx, name)
		}
	case "esbuild", "tsup", "tsdown":
		bundle(a, ctx, name, args)
	case "nx", "turbo":
		workspaceBuild(ctx, name, args)
	case "tsc", "nest":
		if name == "nest" && !slices.Contains(args, "build") {
			return
		}
		if slices.Contains(args, "--noEmit") {
			return
		}
		project := "tsconfig.json"
		if name == "nest" && regularSource(a, ctx, "tsconfig.build.json") {
			project = "tsconfig.build.json"
		}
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
		if !ok && name == "nest" && project == "tsconfig.build.json" && len(args) == 1 && a.files.count >= maxFiles-2 {
			// A build can run out of reads while resolving extends.
			// Retry this config only if its output is selected at startup.
			ctx.output.root = &layer{prev: ctx.output.root, from: ctx.root, dst: ctx.dir, compiled: "nest"}
			return
		}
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
		if ts.AllowJs != nil && *ts.AllowJs {
			// In a mixed tree, tsc can copy a JavaScript server verbatim.
			// Defer the decision until we know the selected entry.
			if dst := absolute(ctx.dir, file); dst != "" {
				ctx.output.root = &layer{prev: ctx.output.root, from: ctx.root, src: ts.RootDir, dst: dst, compiled: "allow-js", implicitRoot: ts.inferred}
			}

			return
		}
	case "dotnet":
		dotnetProject(a, ctx, args)
	case "mvn", "mvnw":
		p := manifest(a, ctx, "pom.xml")
		if sel := option(args, "-pl", "--projects"); sel != "" {
			if !literal(sel) || strings.ContainsAny(sel, ",!") || strings.HasPrefix(sel, "+") {
				return
			}
			ctx.dir = absolute(ctx.dir, sel)
			p = manifest(a, ctx, "pom.xml")
		}
		if p != nil && option(args, "-f", "--file") == "" && slices.ContainsFunc(args, func(arg string) bool { return arg == "package" || arg == "verify" || arg == "install" }) {
			jarOutput(a, ctx, "target", p.name)
		}
	case "gradle", "gradlew":
		p := manifest(a, ctx, "build.gradle")
		if (p != nil || regularSource(a, ctx, "build.gradle.kts")) && (slices.Contains(args, "bootJar") || slices.Contains(args, "jar")) {
			jarOutput(a, ctx, "build/libs", "")
		}
		if p != nil && slices.Contains(args, "installDist") {
			ctx.output.gradleDir = ctx.dir
			ctx.output.gradleLaunchers = p.launchers
		}
	case "mix":
		manifest(a, ctx, "mix.exs")
		if len(args) > 0 && args[0] == "release" {
			mixRelease(ctx.output, ctx.dir, args[1:])
		}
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

// A URL suffix is evidence only. Never resolve or fetch a remote module.
func denoURL(arg string) bool {
	if !strings.HasPrefix(arg, "https://") && !strings.HasPrefix(arg, "http://") {
		return false
	}
	base, _, _ := strings.Cut(arg, "?")
	base, _, _ = strings.Cut(base, "#")

	return typeScriptFile(path.Base(base))
}

func typeScriptFile(name string) bool {
	return literal(name) && slices.Contains([]string{".ts", ".tsx", ".mts", ".cts"}, path.Ext(name))
}

func inferNext(a *analysis, lang, runtime string) {
	if lang == "unknown" {
		// A generated server.js tells us the runtime, but cannot
		// conflict with a known source language in another process.
		a.infer(lang, runtime, 1)
		return
	}
	a.infer(lang, runtime, 2)
}

func packageStart(argv []string) bool {
	return len(argv) >= 2 && slices.Contains([]string{"bun", "npm", "pnpm", "yarn"}, argv[0]) &&
		(slices.Equal(argv[1:], []string{"run", "start"}) || slices.Equal(argv[1:], []string{"start"}))
}

// A dev dependency or tsconfig alone also occurs in JavaScript projects.
// Check conventional app entry files in this project's build snapshot.
// Only check file metadata, without reading source or listing directories.
func nextLanguage(a *analysis, ctx scope, checkStart bool) string {
	p := manifest(a, ctx, "package.json")
	if p == nil || !p.next || checkStart && p.scripts["start"] != "next start" {
		return "unknown"
	}
	config := regularSource(a, ctx, "tsconfig.json")
	for _, dir := range []string{"", "src"} {
		for _, file := range []string{"app/layout", "app/page", "pages/_app", "pages/index"} {
			base := path.Join(dir, file)
			if config && regularSource(a, ctx, base+".tsx") {
				return "typescript"
			}
			if regularSource(a, ctx, base+".jsx") || regularSource(a, ctx, base+".js") {
				return "javascript"
			}
		}
	}

	return "unknown"
}
