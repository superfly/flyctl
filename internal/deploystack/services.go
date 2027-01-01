package deploystack

import (
	"path"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// A manager may start multiple unrelated services. Isolate their execs so
// that the last program cannot overwrite the others' predictions.
func services(a *analysis, ctx scope, name string, args []string) {
	if ctx.supervised {
		a.partial("limit")
		return
	}
	ctx.supervised = true
	previous := a.prediction
	var combined prediction
	run := func(dir string, argv []string) {
		if len(argv) == 0 || !a.step() {
			return
		}
		child := ctx
		child.dir = dir
		a.prediction = a.base
		command(a, child, argv)
		combined = combine(combined, a.prediction)
	}
	if name == "s6-svscan" {
		if len(args) != 1 || strings.HasPrefix(args[0], "-") {
			return
		}
		dir := absolute(ctx.dir, args[0])
		if dir == "" {
			return
		}
		// Probe only explicit copies and conventional service directories.
		// Never enumerate a host directory or follow service symlinks.
		var names []string
		for l := ctx.root; l != nil && a.step(); l = l.prev {
			if rel, ok := strings.CutPrefix(l.dst, dir+"/"); ok {
				first, _, _ := strings.Cut(rel, "/")
				if !strings.HasPrefix(first, ".") {
					add(&names, first)
				}
			}
		}
		for _, child := range []string{"app", "web", "api", "worker", "nginx", "server", "socket", "php", "redis", "cron"} {
			add(&names, child)
		}
		for _, child := range names {
			base := path.Join(dir, child)
			if regularSource(a, ctx, path.Join(base, "run")) && !regularSource(a, ctx, path.Join(base, "down")) {
				run(base, []string{"./run"})
			}
		}
	} else {
		file := option(args, "-c", "--configuration")
		if file == "" {
			file = "/etc/supervisord.conf"
			if !regularSource(a, ctx, file) {
				file = "/etc/supervisor/supervisord.conf"
			}
		}
		file = absolute(ctx.dir, file)
		if file == "" {
			return
		}
		data := a.files.read(ctx.root, file, true)
		var includes []string
		if data != nil {
			includes = supervisorConfig(a, ctx, data, run)
		} else if file == "/etc/supervisor/supervisord.conf" && (a.Base == "debian" || a.Base == "ubuntu") {
			// Debian's standard configuration is supplied by the package.
			includes = []string{"/etc/supervisor/conf.d/*.conf"}
		}
		var files []string
		for _, pattern := range includes {
			if !a.step() {
				break
			}
			if !path.IsAbs(pattern) {
				pattern = path.Join(path.Dir(file), pattern)
			}
			if literal(pattern) {
				add(&files, pattern)
			} else if path.Base(pattern) == "*.conf" && literal(path.Dir(pattern)) {
				// Only expand the glob against named Dockerfile copies.
				for l := ctx.root; l != nil && a.step(); l = l.prev {
					if path.Dir(l.dst) == path.Dir(pattern) && path.Ext(l.dst) == ".conf" {
						add(&files, l.dst)
					}
				}
			}
		}
		slices.Sort(files)
		for _, include := range files {
			if !a.step() {
				break
			}
			if b := a.files.read(ctx.root, include, true); b != nil {
				supervisorConfig(a, ctx, b, run)
			}
		}
	}
	a.prediction = combine(previous, combined)
}

// Supervisor splits command= into argv. Do not treat its contents as a
// shell script, expand substitutions or run disabled programs.
func supervisorConfig(a *analysis, ctx scope, data []byte, run func(string, []string)) []string {
	if !a.consume(len(data)) {
		return nil
	}
	var section, cmd string
	var includes []string
	dir, enabled := ctx.dir, true
	flush := func() {
		if !enabled || cmd == "" || strings.Contains(cmd, "%(") {
			return
		}
		var argv []string
		err := syntax.NewParser().Words(strings.NewReader(cmd), func(w *syntax.Word) bool {
			argv = append(argv, word(w.Parts))
			return len(argv) <= 256
		})
		if err == nil && len(argv) <= 256 {
			run(dir, argv)
		}
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if !a.step() {
			return nil
		}
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			flush()
			section, dir, cmd, enabled = line, ctx.dir, "", true
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		for i, c := range val {
			if (c == ';' || c == '#') && i > 0 && (val[i-1] == ' ' || val[i-1] == '\t') {
				val = val[:i]
				break
			}
		}
		key, val = strings.TrimSpace(key), strings.TrimSpace(val)
		if section == "[include]" && key == "files" {
			includes = append(includes, strings.Fields(val)...)
		}
		if !strings.HasPrefix(section, "[program:") || !strings.HasSuffix(section, "]") {
			continue
		}
		switch key {
		case "command":
			cmd = val
		case "directory":
			dir = absolute(ctx.dir, val)
		case "autostart":
			enabled = slices.Contains([]string{"true", "1", "yes", "on"}, strings.ToLower(val))
		}
	}
	flush()

	return includes
}
