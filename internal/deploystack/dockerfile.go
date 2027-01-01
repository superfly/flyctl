package deploystack

import (
	"bytes"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/moby/buildkit/frontend/dockerfile/instructions"
	"github.com/moby/buildkit/frontend/dockerfile/parser"
)

type image struct {
	entrySet                  bool
	dirs                      map[string]string
	env                       map[string]bool
	root                      *layer
	dir, base                 string
	releaseDir, releaseName   string
	gradleDir                 string
	gradleLaunchers           []string
	created                   []string
	shell, entry, cmd, health []string
}

type graph struct {
	a              *analysis
	stages         []instructions.Stage
	built          map[int]*image
	aliases        map[string]int
	target         int
	shipped        map[int]bool
	args, defaults map[string]string
}

var distrolessNode = regexp.MustCompile(`^gcr\.io/distroless/nodejs[0-9]+(-debian[0-9]+)?([:@]|$)`)

// Expand only literal global ARG defaults in FROM.
var baseArg = regexp.MustCompile(`\$\{?([A-Za-z_][A-Za-z_0-9]*)\}?`)

func dockerfile(a *analysis, in Input) {
	if len(in.Dockerfile) > 256<<10 {
		a.partial("limit")
		return
	}
	parsed, err := parser.Parse(bytes.NewReader(in.Dockerfile))
	if err != nil {
		a.Analysis = "parse_error"
		return
	}
	stages, args, err := instructions.Parse(parsed.AST, nil)
	if err != nil || len(stages) == 0 {
		a.Analysis = "parse_error"
		return
	}
	if len(stages) > 64 || len(parsed.AST.Children) > 1024 {
		a.partial("limit")
		return
	}
	defaults := make(map[string]string)
	for _, cmd := range args {
		for _, kv := range cmd.Args {
			if v, ok := in.BuildArgs[kv.Key]; ok {
				if len(v) < 256 {
					defaults[kv.Key] = v
				}
				continue
			}
			if kv.Value != nil && len(*kv.Value) < 256 {
				value := *kv.Value
				if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
					value = value[1 : len(value)-1]
				}
				defaults[kv.Key] = value
			}
		}
	}
	g := graph{a: a, args: in.BuildArgs, defaults: defaults, stages: stages, target: len(stages) - 1, aliases: map[string]int{}, built: map[int]*image{}}
	for i, s := range stages {
		if s.Name != "" {
			g.aliases[strings.ToLower(s.Name)] = i
		}
		if len(s.BaseName) > 512 {
			a.partial("limit")
			return
		}
		stages[i].BaseName = baseArg.ReplaceAllStringFunc(s.BaseName, func(v string) string {
			if val, ok := defaults[strings.Trim(v, "${}")]; ok {
				return val
			}
			return v
		})
	}
	if in.Target != "" {
		var ok bool
		g.target, ok = g.aliases[strings.ToLower(in.Target)]
		if !ok {
			a.Analysis = "unavailable"
			return
		}
	}
	// Every ancestor in the final FROM chain contributes its filesystem.
	g.shipped = map[int]bool{}
	for i := g.target; ; {
		g.shipped[i] = true
		parent, ok := g.aliases[strings.ToLower(stages[i].BaseName)]
		if !ok || parent >= i {
			break
		}
		i = parent
	}
	final := g.build(g.target)
	a.files.startup = true
	if len(g.built) > 1 {
		add(&a.Flags, "multistage")
	}
	if strings.Contains(final.base, "$") {
		a.partial("dynamic_path")
	} else {
		baseImage(a, final.base)
	}
	a.base = a.prediction
	current := scope{dir: final.dir, root: final.root, phase: "startup"}
	if len(in.Processes) == 0 {
		argv := append(slices.Clone(final.entry), final.cmd...)
		if len(argv) > 0 {
			add(&a.Evidence, "entrypoint_exec")
			// The official Deno image supplies the entrypoint. A bare
			// "run" in any other image is not a Deno invocation.
			if !final.entrySet && (argv[0] == "run" || argv[0] == "task") && officialBase(final.base, "denoland/deno") {
				argv = append([]string{"deno"}, argv...)
			}
			if !final.entrySet && typeScriptFile(argv[0]) && distrolessNode.MatchString(final.base) {
				argv = append([]string{"node"}, argv...)
			}
			command(a, current, argv)
			// A non-shell wrapper can hide a conventional package launcher.
			// Use only a weak project hint, without executing its arguments.
			if a.strength == 0 && (a.Runtime == "bun" || a.Runtime == "node") && len(final.entry) == 1 && strings.HasSuffix(final.entry[0], ".js") && packageStart(final.cmd) {
				a.infer(nextLanguage(a, current, true), a.Runtime, 1)
			}
		}
	} else {
		add(&a.Evidence, "process_command")
		var combined prediction
		for _, argv := range in.Processes {
			if !a.step() {
				break
			}
			a.prediction = a.base
			command(a, current, argv)
			combined = combine(combined, a.prediction)
		}
		if combined.Language != "" {
			a.prediction = combined
		}
	}
	if len(in.Release) > 0 {
		add(&a.Evidence, "release_command")
		current.phase = "release"
		command(a, current, in.Release)
	}
	current.phase = "healthcheck"
	command(a, current, final.health)
}

func (g *graph) previous(name string, before int) *image {
	index, ok := g.aliases[strings.ToLower(name)]
	if !ok {
		var err error
		index, err = strconv.Atoi(name)
		if err != nil {
			return nil
		}
	}
	if index < 0 || index >= before {
		return nil
	}

	return g.build(index)
}

func (g *graph) build(index int) *image {
	if built := g.built[index]; built != nil {
		return built
	}
	s := g.stages[index]
	img := &image{dirs: map[string]string{}, env: map[string]bool{}, base: s.BaseName, dir: "/", shell: []string{"/bin/sh", "-c"}}
	if parent := g.previous(s.BaseName, index); parent != nil {
		*img = *parent
		img.dirs = maps.Clone(parent.dirs)
		img.env = maps.Clone(parent.env)
		img.created = slices.Clone(parent.created)
	} else if officialBase(s.BaseName, "golang") || officialBase(s.BaseName, "library/golang") {
		img.dir = "/go"
	} else if officialBase(s.BaseName, "php") || officialBase(s.BaseName, "library/php") || officialBase(s.BaseName, "dunglas/frankenphp") {
		img.dirs["PHP_INI_DIR"] = "/usr/local/etc/php"
	}
	g.built[index] = img
	cmdSet := false
	for _, inst := range s.Commands {
		if !g.a.step() {
			break
		}
		switch c := inst.(type) {
		case *instructions.ArgCommand:
			for _, arg := range c.Args {
				if img.env[arg.Key] {
					continue
				}
				value, override := g.args[arg.Key]
				if !override {
					if arg.Value != nil {
						value = *arg.Value
					} else if _, inherited := img.dirs[arg.Key]; inherited {
						continue
					} else {
						value = g.defaults[arg.Key]
					}
				}
				img.dirs[arg.Key] = directoryPath(value, img.dirs)
			}
		case *instructions.EnvCommand:
			// Values within one ENV see the previous instruction's values.
			next := make(map[string]string, len(c.Env))
			for _, kv := range c.Env {
				next[kv.Key] = directoryPath(kv.Value, img.dirs)
				img.env[kv.Key] = true
			}
			maps.Copy(img.dirs, next)
		case *instructions.WorkdirCommand:
			img.dir = absolute(img.dir, directoryPath(c.Path, img.dirs))
			if img.dir == "" {
				g.a.partial("dynamic_path")
			}
		case *instructions.ShellCommand:
			img.shell = c.Shell
		case *instructions.EntrypointCommand:
			img.entrySet = true
			img.entry = argv(img.shell, c.ShellDependantCmdLine)
			if !cmdSet {
				img.cmd = nil
			}
		case *instructions.CmdCommand:
			cmdSet = true
			img.cmd = argv(img.shell, c.ShellDependantCmdLine)
		case *instructions.HealthCheckCommand:
			img.health = nil
			if test := c.Health.Test; len(test) > 1 {
				img.health = test[1:]
				if test[0] == "CMD-SHELL" {
					img.health = append(slices.Clone(img.shell), test[1:]...)
				}
			}
		case *instructions.CopyCommand:
			g.copy(img, index, c)
		case *instructions.AddCommand:
			// Only the context root is unambiguously a local directory.
			if len(c.SourcePaths) == 1 && (c.SourcePaths[0] == "." || c.SourcePaths[0] == "./") && len(c.SourceContents) == 0 && c.Checksum == "" {
				g.copy(img, index, &instructions.CopyCommand{SourcesAndDest: c.SourcesAndDest, ExcludePatterns: c.ExcludePatterns})
				continue
			}
			// Other ADD sources may fetch a URL or extract an archive.
			img.root = &layer{prev: img.root, dst: absolute(img.dir, c.DestPath), external: true}
			g.a.partial("external_input")
		case *instructions.RunCommand:
			g.run(img, index, c)
		}
	}

	return img
}

// Resolve only a leading path component with a literal absolute value.
// Never substitute into commands.
func directoryPath(s string, dirs map[string]string) string {
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		s = s[1 : len(s)-1]
	}
	if !strings.HasPrefix(s, "$") {
		return s
	}
	head, _, _ := strings.Cut(s, "/")
	key := strings.TrimPrefix(head, "$")
	if strings.HasPrefix(key, "{") && strings.HasSuffix(key, "}") {
		key = key[1 : len(key)-1]
	}
	if v := dirs[key]; path.IsAbs(v) && literal(v) && len(v) <= 4096-len(s) {
		return v + s[len(head):]
	}

	return s
}

func argv(shell []string, c instructions.ShellDependantCmdLine) []string {
	if c.PrependShell && (len(shell) == 0 || !shellName(path.Base(shell[0]))) {
		return []string{dynamic}
	}
	if c.PrependShell {
		return append(slices.Clone(shell), c.CmdLine...)
	}

	return c.CmdLine
}

// Only expand declared platform selectors with known values. Never
// guess a remote builder's platform from the machine running flyctl.
var platformArg = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z_0-9]*\}|\$[A-Za-z_][A-Za-z_0-9]*`)

func platformSource(src string, vars, overrides map[string]string) string {
	if len(src) > 4096 {
		return src
	}
	return platformArg.ReplaceAllStringFunc(src, func(token string) string {
		key := strings.Trim(token, "{}$")
		value, declared := vars[key]
		if !declared {
			return token
		}
		switch key {
		case "TARGETOS", "OS":
			if value == "linux" {
				return value
			}
		case "TARGETARCH", "ARCH":
			if value == "amd64" || value == "arm64" {
				return value
			}
		case "TARGETPLATFORM":
			if value == "linux/amd64" || value == "linux/arm64" {
				return value
			}
		case "TARGETVARIANT":
			if v, known := overrides[key]; known && value == v && (v == "" || v == "v8") {
				return v
			}
		}

		return token
	})
}

func (g *graph) copy(img *image, index int, c *instructions.CopyCommand) {
	dst := absolute(img.dir, directoryPath(c.DestPath, img.dirs))
	pm, err := newExclusions(c.ExcludePatterns)
	if err != nil || dst == "" || len(c.SourceContents) > 0 || c.Parents {
		g.a.partial("dynamic_path")
		img.root = &layer{prev: img.root, dst: dst, external: true}
		return
	}
	if pm != nil && pm.exact.Exclusions() && !g.a.files.checkAliases {
		clear(g.a.files.stats)
		g.a.files.checkAliases = true
	}
	var from *image
	if c.From != "" {
		from = g.previous(c.From, index)
		if from != nil {
			add(&g.a.Evidence, "stage_copy")
		} else {
			g.a.partial("external_input")
		}
	}
	for _, src := range c.SourcePaths {
		if from != nil {
			src = directoryPath(src, img.dirs)
		} else if c.From == "" && strings.Contains(src, "$") {
			src = platformSource(src, img.dirs, g.args)
		}
		if !g.a.step() {
			break
		}
		l := &layer{prev: img.root, dst: dst, excluded: pm}
		img.root = l
		if from != nil && pm == nil && copyDistribution(g.a, img, from, src, dst) {
			if literal(src) {
				l.from, l.src = from.root, src
			} else {
				l.external = true
			}

			continue
		}
		directoryDest := len(c.SourcePaths) > 1 || strings.HasSuffix(c.DestPath, "/") || dst == img.dir || img.base != "scratch" && slices.Contains(executableDirs, dst)
		created := slices.Contains(img.created, dst)
		if from != nil && pm == nil && (strings.HasSuffix(src, ".jar") || strings.Contains(src, "/*/")) {
			if kind := packagedArtifact(g.a, from.root, src); kind != "" && ((!directoryDest && !created) || literal(path.Base(src))) {
				if directoryDest || created {
					l.dst = path.Join(dst, path.Base(src))
				}
				l.compiled = kind
				continue
			}
		}
		// Resolve a requested basename without enumerating wildcard matches.
		if dir, leaf := path.Split(src); pm == nil && strings.Count(leaf, "*") == 1 &&
			(strings.HasSuffix(c.DestPath, "/") || dst == img.dir) && literal(strings.Replace(src, "*", "x", 1)) {
			l.pattern = leaf
			src = dir + "."
		}
		if !literal(src) || strings.Contains("/"+src+"/", "/../") {
			l.external = true
			g.a.partial("dynamic_path")
			continue
		}
		l.src = path.Clean(strings.TrimPrefix(src, "/"))
		if c.From != "" {
			l.src = path.Join("/", src)
			if from == nil || from.root == nil {
				l.external = true
			} else {
				l.from = from.root
				if pm == nil && strings.HasSuffix(l.src, "/.next/standalone") {
					project := scope{dir: path.Dir(path.Dir(l.src)), root: from.root}
					lang := nextLanguage(g.a, project, false)
					img.root = &layer{prev: l, dst: path.Join(dst, "server.js"), compiled: "next:" + lang}
					// A workspace can retain its path relative to the
					// monorepo's build root inside the standalone tree.
					if sub, ok := strings.CutPrefix(project.dir, from.dir+"/"); from.dir != "" && ok {
						img.root = &layer{prev: img.root, dst: path.Join(dst, sub, "server.js"), compiled: "next:" + lang}
					}
				}
			}
		}
		// mkdir supplies a directory hint, but a generated source may
		// itself be a directory. Only append a known filename.
		if created && !directoryDest && from != nil {
			file, kind := g.a.files.resolve(from.root, l.src)
			directoryDest = file != "" || kind != "" && kind != "generated"
		}
		if l.pattern == "" && l.src != "." && l.src != "/" && (directoryDest || created && c.From == "") {
			dir := strings.HasSuffix(src, "/") || strings.HasSuffix(l.src, "/.next/standalone")
			if from != nil {
				dir = dir || from.dir == l.src || g.a.files.directory(from.root, l.src)
			}
			if c.From == "" {
				if info := g.a.files.info(l.src); info != nil {
					dir = info.IsDir()
				}
			}
			if !dir {
				l.dst = path.Join(dst, path.Base(src))
			}
		}
		if g.shipped[index] && (c.From == "" || from != nil) && (dst == "/usr/share/nginx/html" || dst == "/usr/share/caddy") {
			g.a.Workload = "static"
		}
	}
}

func (g *graph) run(img *image, index int, c *instructions.RunCommand) {
	ctx := scope{dir: img.dir, root: img.root, phase: "build", output: img}
	if g.shipped[index] {
		ctx.phase = "final_stage"
	}
	if err := c.Expand(func(s string) (string, error) { return s, nil }); err != nil {
		g.a.partial("parse_error")
		return
	}
	for _, mount := range instructions.GetMounts(c) {
		if mount.Type == instructions.MountTypeCache {
			add(&g.a.Flags, "cache_mount")
		}
		if mount.Target == "" {
			continue
		}
		l := &layer{prev: ctx.root, mount: true, dst: absolute(img.dir, mount.Target), src: path.Clean(strings.TrimPrefix(mount.Source, "/"))}
		l.external = mount.Type != instructions.MountTypeBind || !literal(l.src) || strings.HasPrefix(l.src, "..") || l.dst == ""
		if !l.external && mount.From != "" {
			from := g.previous(mount.From, index)
			if from == nil || from.root == nil {
				l.external = true
			} else {
				l.from = from.root
				l.src = path.Join("/", l.src)
			}
		}
		ctx.root = l
	}
	if len(c.Files) > 0 {
		if len(c.Files) == 1 && len(c.CmdLine) == 1 && strings.HasPrefix(c.CmdLine[0], "<<") && len(strings.Fields(c.CmdLine[0])) == 1 {
			script(g.a, ctx, c.Files[0].Data, nil)
		} else {
			g.a.partial("dynamic_command")
		}

		return
	}
	command(g.a, ctx, argv(img.shell, c.ShellDependantCmdLine))
}

func officialBase(ref, repository string) bool {
	ref, _, _ = strings.Cut(strings.TrimPrefix(ref, "docker.io/"), "@")
	name, _, _ := strings.Cut(ref, ":")

	return name == repository
}
