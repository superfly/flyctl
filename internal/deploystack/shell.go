package deploystack

import (
	"path"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// Keep call-site information so a script shared between a build and release
// contributes evidence to both. Depth spans shell and package script calls.
type scope struct {
	root        *layer
	output      *image
	phase, dir  string
	previous    string
	conditional bool
	concurrent  bool
	depth       int
	chain       []string
}

func descend(a *analysis, ctx *scope, id string) bool {
	if ctx.depth >= 2 || slices.Contains(ctx.chain, id) {
		a.partial("limit")
		return false
	}
	ctx.chain = append(ctx.chain, id)
	ctx.depth++

	return true
}

func follow(a *analysis, ctx scope, name string, args []string, explicit bool) {
	file := absolute(ctx.dir, name)
	if file == "" {
		a.partial("dynamic_path")
		return
	}
	if !descend(a, &ctx, file) {
		return
	}
	data := a.files.read(ctx.root, file, true)
	if data == nil {
		return
	}
	body := string(data)
	first, _, _ := strings.Cut(body, "\n")
	if !explicit && !strings.HasPrefix(first, "#!") && path.Ext(name) != ".sh" {
		a.partial("unknown_interpreter")
		return
	}
	add(&a.Evidence, "script")
	if ctx.phase == "startup" {
		add(&a.Flags, "shell_wrapper")
	}
	script(a, ctx, body, args)
}

func script(a *analysis, ctx scope, body string, args []string) {
	if strings.HasPrefix(body, "#!") {
		header, _, _ := strings.Cut(body[2:], "\n")
		fields := strings.Fields(header)
		if len(fields) > 1 && path.Base(fields[0]) == "env" {
			fields = fields[1:]
		}
		if len(fields) == 0 || !shellName(path.Base(fields[0])) {
			a.partial("unknown_interpreter")
			return
		}
	}
	if len(body) > maxFileSize || !a.step() || !a.consume(len(body)) {
		a.partial("limit")
		return
	}
	src, err := syntax.NewParser().Parse(strings.NewReader(body), "")
	if err != nil {
		a.partial("parse_error")
		return
	}
	sh := shell{a: a, args: args, functions: map[string]*syntax.Stmt{}}
	sh.list(ctx, src.Stmts)
}

func shellName(name string) bool {
	return name == "sh" || name == "bash" || name == "ash" || name == "dash"
}

// Use an impossible path component for nonliteral arguments. Never shift
// them out of argv, which could turn an argument into the command.
const dynamic = "\x00"

func word(parts []syntax.WordPart) string {
	var out strings.Builder
	for _, p := range parts {
		switch x := p.(type) {
		case *syntax.Lit:
			out.WriteString(x.Value)
		case *syntax.SglQuoted:
			out.WriteString(x.Value)
		case *syntax.DblQuoted:
			out.WriteString(word(x.Parts))
		case *syntax.ParamExp:
			if x.Param == nil || x.Param.Value != "@" || x.Exp != nil || x.Slice != nil || x.Length || x.Repl != nil {
				return dynamic
			}
			out.WriteString("\x00@")
		default:
			return dynamic
		}
	}

	return out.String()
}

type shell struct {
	a         *analysis
	args      []string
	functions map[string]*syntax.Stmt
}

func (s *shell) list(ctx scope, stmts []*syntax.Stmt) bool {
	for _, stmt := range stmts {
		if !s.a.step() {
			return false
		}
		if s.stmt(&ctx, stmt) {
			return true
		}
	}

	return false
}

func (s *shell) stmt(ctx *scope, stmt *syntax.Stmt) bool {
	if !s.a.step() {
		return true
	}
	branch := *ctx
	branch.conditional = true
	switch c := stmt.Cmd.(type) {
	case *syntax.CallExpr:
		var argv []string
		for _, arg := range c.Args {
			v := word(arg.Parts)
			if v == "\x00@" {
				argv = append(argv, s.args...)
			} else {
				argv = append(argv, v)
			}
			if len(argv) > 256 {
				s.a.partial("limit")
				return false
			}
		}
		if len(argv) == 0 {
			return false
		}
		if fn := s.functions[argv[0]]; fn != nil {
			call := *ctx
			if descend(s.a, &call, "func:"+argv[0]) {
				child := *s
				child.args = argv[1:]
				child.stmt(&call, fn)
			}

			return false
		}
		switch argv[0] {
		case "exit", "return":
			return true
		case "cd":
			ctx.dir = ""
			ctx.previous = branch.dir
			if len(argv) == 2 {
				if argv[1] == "-" {
					ctx.dir = branch.previous
				} else {
					ctx.dir = absolute(branch.dir, argv[1])
				}
			}
			if ctx.dir == "" {
				s.a.partial("dynamic_path")
			}
		default:
			// An unconditional exec replaces the wrapper and earlier helpers.
			if argv[0] == "exec" && len(argv) > 1 && ctx.phase == "startup" && !ctx.conditional {
				s.a.prediction = s.a.base
			}
			command(s.a, *ctx, argv)
		}

		return argv[0] == "exec" && len(argv) > 1
	case *syntax.FuncDecl:
		if c.Name != nil {
			s.functions[c.Name.Value] = c.Body
		}
	case *syntax.BinaryCmd:
		if c.Op == syntax.AndStmt || c.Op == syntax.OrStmt {
			s.stmt(ctx, c.X)
			branch.dir, branch.previous = ctx.dir, ctx.previous
			s.stmt(&branch, c.Y)
			if c.Op == syntax.AndStmt {
				ctx.dir, ctx.previous = branch.dir, branch.previous
			}
		} else {
			left, right := *ctx, *ctx
			s.stmt(&left, c.X)
			s.stmt(&right, c.Y)
		}
	case *syntax.IfClause:
		// An exhaustive dispatcher in which every arm execs or exits
		// cannot fall through to a trailing fallback command.
		terminal := true
		for clause := c; clause != nil && s.a.step(); clause = clause.Else {
			s.list(branch, clause.Cond)
			if !s.list(branch, clause.Then) {
				terminal = false
			}
			if len(clause.Cond) == 0 {
				return terminal
			}
		}
	case *syntax.CaseClause:
		for _, item := range c.Items {
			s.list(branch, item.Stmts)
		}
	case *syntax.WhileClause:
		s.list(branch, c.Cond)
		s.list(branch, c.Do)
	case *syntax.ForClause:
		s.list(branch, c.Do)
	case *syntax.Block:
		s.list(*ctx, c.Stmts)
	case *syntax.Subshell:
		s.list(*ctx, c.Stmts)
	}

	return false
}

// concurrently takes separate shell commands as positional arguments. Stop
// on unknown options so their values cannot be reinterpreted as commands.
func concurrentScripts(a *analysis, ctx scope, args []string) {
	// Inline child commands share the caller's script depth. Bound
	// nested lists separately so a child can still call a package script.
	if ctx.concurrent {
		a.partial("limit")
		return
	}
	ctx.concurrent = true
	var combined prediction
	previous := a.prediction
	for len(args) > 0 {
		key, _, inline := strings.Cut(args[0], "=")
		switch key {
		case "-k", "--kill-others", "--kill-others-on-fail":
		case "-n", "--names", "--kill-signal", "-c", "--prefix-colors", "-p", "--prefix":
			if !inline && len(args) > 1 {
				args = args[1:]
			}
		default:
			if strings.HasPrefix(key, "-") || strings.Contains(args[0], dynamic) {
				a.partial("dynamic_command")
				a.prediction = previous
				return
			}
			a.prediction = a.base
			script(a, ctx, args[0], nil)
			combined = combine(combined, a.prediction)
		}
		args = args[1:]
	}
	a.prediction = combine(previous, combined)
}
