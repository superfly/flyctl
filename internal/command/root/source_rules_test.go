package root

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// These tests check rules over flyctl's Go source rather than its command
// tree: patterns that keep prompts, output and exit statuses predictable for
// scripts and coding agents, which a code review can easily miss.
//
// Files that break a rule today are listed in source_allowlist_test.go with
// how many times. A file may not break a rule more often than its entry says,
// and an entry that's higher than needed fails too, so the counts only go
// down. Never add an entry for a new file. A file the rule deliberately
// doesn't hold for goes in the rule's exceptions instead, with the reason.

// repoRoot is the repository root, relative to this package.
const repoRoot = "../../.."

// sourceFile is a parsed non-test Go file, keyed by its slash-separated path
// from the repository root.
type sourceFile struct {
	path string
	fset *token.FileSet
	file *ast.File
}

var parsedSources []sourceFile

// skippedDirs aren't flyctl's own runtime code.
var skippedDirs = map[string]bool{
	"test":  true, // preflight tests and their helpers
	"tools": true,
	"deps":  true,
}

// sources parses every non-test Go file in the repository once.
func sources(t *testing.T) []sourceFile {
	t.Helper()

	if parsedSources != nil {
		return parsedSources
	}

	err := filepath.WalkDir(repoRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(repoRoot, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)

		if d.IsDir() {
			if rel != "." && (strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata" || d.Name() == "node_modules" || skippedDirs[rel]) {
				return filepath.SkipDir
			}

			return nil
		}

		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
			return nil
		}

		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}

		parsedSources = append(parsedSources, sourceFile{path: rel, fset: fset, file: f})

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(parsedSources) < 500 {
		t.Fatalf("parsed only %d files; the source walk is broken", len(parsedSources))
	}

	return parsedSources
}

// importName returns the name f uses for the package at importPath, or "" if
// f doesn't import it.
func importName(f *ast.File, importPath string) string {
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil || p != importPath {
			continue
		}

		if imp.Name != nil {
			return imp.Name.Name
		}

		// The package name Go convention gives the last path element:
		// survey/v2 is survey, go-colorable is colorable.
		name := path.Base(importPath)
		if strings.HasPrefix(name, "v") && strings.Trim(name[1:], "0123456789") == "" {
			name = path.Base(path.Dir(importPath))
		}
		name = strings.TrimPrefix(name, "go-")

		return strings.TrimSuffix(name, ".go")
	}

	return ""
}

// pkgRefs returns the positions where sf refers to a member of the package at
// importPath for which keep returns true.
func pkgRefs(sf sourceFile, importPath string, keep func(member string) bool) []token.Position {
	name := importName(sf.file, importPath)
	if name == "" || name == "_" || name == "." {
		return nil
	}

	var out []token.Position
	ast.Inspect(sf.file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}

		if id, ok := sel.X.(*ast.Ident); ok && id.Name == name && keep(sel.Sel.Name) {
			out = append(out, sf.fset.Position(sel.Pos()))
		}

		return true
	})

	return out
}

// builtinCalls returns the positions where sf calls one of the named
// builtins, such as println.
func builtinCalls(sf sourceFile, names ...string) []token.Position {
	var out []token.Position
	ast.Inspect(sf.file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}

		if id, ok := call.Fun.(*ast.Ident); ok {
			for _, name := range names {
				if id.Name == name {
					out = append(out, sf.fset.Position(call.Pos()))
				}
			}
		}

		return true
	})

	return out
}

// sourceRule is one check over the source. inScope picks the files the rule
// applies to (nil means all); find returns where a file breaks the rule; fix
// says what to do instead. exceptions are files the rule deliberately doesn't
// hold for, each with the reason.
type sourceRule struct {
	inScope    func(path string) bool
	find       func(sf sourceFile) []token.Position
	fix        string
	exceptions map[string]string
}

// checkSourceRule reports sourceRuleFailures as test errors.
func checkSourceRule(t *testing.T, allowlist map[string]int, r sourceRule) {
	t.Helper()

	for _, failure := range sourceRuleFailures(sources(t), allowlist, r) {
		t.Error(failure)
	}
}

// sourceRuleFailures compares where files break r with its exceptions and
// allowlist, a map from file path to the number of breaks allowed in it.
func sourceRuleFailures(files []sourceFile, allowlist map[string]int, r sourceRule) []string {
	var failures []string

	for p, reason := range r.exceptions {
		if strings.TrimSpace(reason) == "" {
			failures = append(failures, fmt.Sprintf("exception %q has no reason: say why the rule doesn't apply", p))
		}
		if _, ok := allowlist[p]; ok {
			failures = append(failures, fmt.Sprintf("%q is both an exception and allowlisted: keep one", p))
		}
	}

	seen := map[string]bool{}
	for _, sf := range files {
		if r.inScope != nil && !r.inScope(sf.path) {
			continue
		}
		seen[sf.path] = true

		found := r.find(sf)
		if _, excepted := r.exceptions[sf.path]; excepted {
			if len(found) == 0 {
				failures = append(failures, fmt.Sprintf("%s now follows this rule: delete its exception", sf.path))
			}
			continue
		}

		allowed := allowlist[sf.path]
		switch {
		case len(found) > allowed:
			var where []string
			for _, pos := range found {
				where = append(where, fmt.Sprintf("%s:%d", sf.path, pos.Line))
			}
			failures = append(failures, fmt.Sprintf("%s: %d found, %d allowed: %s (or, if the rule really doesn't fit this file, add it to the rule's exceptions with the reason)\n\t%s",
				sf.path, len(found), allowed, r.fix, strings.Join(where, "\n\t")))
		case len(found) < allowed:
			failures = append(failures, fmt.Sprintf("%s: allowlist says %d but only %d left: lower the entry to %d (delete it at 0)",
				sf.path, allowed, len(found), len(found)))
		}
	}

	for p := range allowlist {
		if !seen[p] {
			failures = append(failures, fmt.Sprintf("allowlist entry %q isn't a file this rule checks: delete it", p))
		}
	}
	for p := range r.exceptions {
		if !seen[p] {
			failures = append(failures, fmt.Sprintf("exception %q isn't a file this rule checks: delete it", p))
		}
	}

	sort.Strings(failures)

	return failures
}

func underAny(p string, dirs ...string) bool {
	for _, d := range dirs {
		if strings.HasPrefix(p, d+"/") {
			return true
		}
	}

	return false
}

// Prompts go through internal/prompt, which fails fast, naming what to pass,
// when there's no one to answer: no terminal, FLY_NO_PROMPT, or a coding
// agent. A survey call anywhere else ignores all three and can hang a script.
func TestSource_PromptsGoThroughPromptPackage(t *testing.T) {
	checkSourceRule(t, surveyOutsidePromptAllowlist, sourceRule{
		inScope: func(p string) bool { return !underAny(p, "internal/prompt") },
		find: func(sf sourceFile) []token.Position {
			return pkgRefs(sf, "github.com/AlecAivazis/survey/v2", func(member string) bool {
				return strings.HasPrefix(member, "Ask")
			})
		},
		fix: "prompt through internal/prompt (prompt.Confirm, prompt.Select, ...), not survey directly",
	})
}

// An error that a command can't go on without a terminal is a
// prompt.NonInteractiveError, which names the flag or argument to pass. The
// CLI recognizes it, explains why prompts are off and, with --json, reports
// it as needs_input. A plain error with the same words gets none of that.
func TestSource_NonInteractiveErrorsAreTyped(t *testing.T) {
	checkSourceRule(t, untypedNonInteractiveAllowlist, sourceRule{
		inScope: func(p string) bool { return !underAny(p, "internal/prompt") },
		find:    untypedNonInteractiveErrors,
		fix:     `return prompt.NonInteractiveError("... when not running interactively: pass --flag"), not errors.New or fmt.Errorf`,
		exceptions: map[string]string{
			"internal/cli/cli.go": "matches the phrase to recognize the untyped errors still in the allowlist above; it doesn't return one",
		},
	})
}

// untypedNonInteractiveErrors returns string literals that say "not running
// interactively" outside a prompt.NonInteractiveError conversion.
func untypedNonInteractiveErrors(sf sourceFile) []token.Position {
	promptPkg := importName(sf.file, "github.com/superfly/flyctl/internal/prompt")

	typed := map[ast.Node]bool{}
	ast.Inspect(sf.file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || promptPkg == "" {
			return true
		}

		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "NonInteractiveError" {
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == promptPkg {
				for _, arg := range call.Args {
					ast.Inspect(arg, func(n ast.Node) bool {
						typed[n] = true

						return true
					})
				}
			}
		}

		return true
	})

	var out []token.Position
	ast.Inspect(sf.file, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if ok && lit.Kind == token.STRING && !typed[lit] && strings.Contains(lit.Value, "not running interactively") {
			out = append(out, sf.fset.Position(lit.Pos()))
		}

		return true
	})

	return out
}

// Color goes through iostreams' ColorScheme, which turns it off when output
// isn't a terminal or NO_COLOR is set. aurora's package functions always emit
// escape codes, which end up in files, pipes and agent transcripts.
func TestSource_ColorGoesThroughIOStreams(t *testing.T) {
	checkSourceRule(t, auroraColorAllowlist, sourceRule{
		inScope: func(p string) bool { return !underAny(p, "iostreams") },
		find: func(sf sourceFile) []token.Position {
			return pkgRefs(sf, "github.com/logrusorgru/aurora", func(member string) bool {
				// NewAurora(enabled) and the types don't color anything themselves.
				return member != "NewAurora" && member != "Aurora" && member != "Value" && member != "Color"
			})
		},
		fix: "color with iostreams.FromContext(ctx).ColorScheme() (cs.Bold, cs.Green, ...), not aurora's package functions",
	})
}

// A command writes results to iostreams.Out and everything else to
// iostreams.ErrOut. Writing to the process's stdout directly bypasses that:
// tests can't capture it, and progress or hints printed this way corrupt
// --json output and anything piped.
func TestSource_CommandsWriteThroughIOStreams(t *testing.T) {
	checkSourceRule(t, directStdoutAllowlist, sourceRule{
		inScope: func(p string) bool { return underAny(p, "internal/command", "internal/render") },
		find: func(sf sourceFile) []token.Position {
			found := pkgRefs(sf, "fmt", func(member string) bool {
				return member == "Print" || member == "Printf" || member == "Println"
			})
			found = append(found, pkgRefs(sf, "os", func(member string) bool { return member == "Stdout" })...)
			found = append(found, pkgRefs(sf, "github.com/mattn/go-colorable", func(member string) bool { return member == "NewColorableStdout" })...)

			return append(found, builtinCalls(sf, "print", "println")...)
		},
		fix: "write results to iostreams.FromContext(ctx).Out and messages to its ErrOut, not fmt.Print*, println or os.Stdout; hand a subprocess io.Out too",
	})
}

// Input comes from flags, arguments and internal/prompt. Reading os.Stdin
// directly skips the checks internal/prompt makes before it asks anything,
// and tests can't feed it.
func TestSource_CommandsDontReadStdinDirectly(t *testing.T) {
	checkSourceRule(t, directStdinAllowlist, sourceRule{
		inScope: func(p string) bool { return underAny(p, "internal/command") },
		find: func(sf sourceFile) []token.Position {
			return pkgRefs(sf, "os", func(member string) bool { return member == "Stdin" })
		},
		fix: "take input from flags, arguments or internal/prompt; when a command does read stdin (a file piped in, or a terminal handed to a subprocess), use iostreams.FromContext(ctx).In",
	})
}

// Only main and internal/cli decide the exit status, from the error a command
// returns. A command that calls os.Exit skips the error report (and the JSON
// error envelope), metrics and deferred cleanup, and picks a status the rest
// of flyctl doesn't know about.
func TestSource_OnlyTheCLIExits(t *testing.T) {
	checkSourceRule(t, osExitAllowlist, sourceRule{
		// cmd/ and scripts/ hold separate programs, which exit as they like.
		inScope: func(p string) bool { return p != "main.go" && !underAny(p, "internal/cli", "cmd", "scripts") },
		find: func(sf sourceFile) []token.Position {
			return pkgRefs(sf, "os", func(member string) bool { return member == "Exit" })
		},
		fix: "return an error (or flyerr.ExitCodeError to relay another program's status) instead of calling os.Exit",
	})
}

// fakeSource parses src as a file at p.
func fakeSource(t *testing.T, p, src string) sourceFile {
	t.Helper()

	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, p, src, 0)
	if err != nil {
		t.Fatal(err)
	}

	return sourceFile{path: p, fset: fset, file: f}
}

// The rules must find what they look for under any import name.
func TestPkgRefs(t *testing.T) {
	sf := fakeSource(t, "x.go", `package x

import (
	au "github.com/logrusorgru/aurora"
	"fmt"
	"github.com/AlecAivazis/survey/v2"
	"github.com/superfly/flyctl/internal/prompt"
)

func f() error {
	fmt.Println(au.Bold("x"))
	_ = au.NewAurora(true)
	println("debug")
	_ = survey.AskOne(nil, nil)
	if true {
		return prompt.NonInteractiveError("an app must be specified when not running interactively")
	}
	return fmt.Errorf("a name must be specified when not running interactively")
}
`)

	colors := pkgRefs(sf, "github.com/logrusorgru/aurora", func(m string) bool { return m != "NewAurora" })
	if len(colors) != 1 || colors[0].Line != 11 {
		t.Errorf("aurora refs = %v, want one on line 11", colors)
	}

	if prints := pkgRefs(sf, "fmt", func(m string) bool { return m == "Println" }); len(prints) != 1 {
		t.Errorf("fmt refs = %v, want one", prints)
	}

	if asks := pkgRefs(sf, "github.com/AlecAivazis/survey/v2", func(m string) bool { return strings.HasPrefix(m, "Ask") }); len(asks) != 1 {
		t.Errorf("survey refs = %v, want one: the v2 suffix isn't the package name", asks)
	}

	if got := importName(fakeSource(t, "y.go", "package y\nimport \"github.com/mattn/go-colorable\"\n").file, "github.com/mattn/go-colorable"); got != "colorable" {
		t.Errorf("go-colorable imports as %q, want colorable", got)
	}

	if calls := builtinCalls(sf, "println"); len(calls) != 1 || calls[0].Line != 13 {
		t.Errorf("println calls = %v, want one on line 13", calls)
	}

	if untyped := untypedNonInteractiveErrors(sf); len(untyped) != 1 || untyped[0].Line != 18 {
		t.Errorf("untyped non-interactive errors = %v, want only the fmt.Errorf on line 18", untyped)
	}
}

// The checker itself: allowlists only shrink, and exceptions need a reason
// and must still be needed.
func TestSourceRuleFailures(t *testing.T) {
	files := []sourceFile{
		fakeSource(t, "a.go", "package x\nfunc f() { println(1); println(2) }\n"),
		fakeSource(t, "b.go", "package x\nfunc f() {}\n"),
		fakeSource(t, "c.go", "package x\nfunc f() { println(1) }\n"),
	}
	r := sourceRule{find: func(sf sourceFile) []token.Position { return builtinCalls(sf, "println") }, fix: "don't"}

	cases := []struct {
		name       string
		allowlist  map[string]int
		exceptions map[string]string
		want       []string // substrings, one per expected failure
	}{
		{"all listed", map[string]int{"a.go": 2, "c.go": 1}, nil, nil},
		{"new break", map[string]int{"a.go": 2}, nil, []string{"c.go: 1 found, 0 allowed"}},
		{"more than allowed", map[string]int{"a.go": 1, "c.go": 1}, nil, []string{"a.go: 2 found, 1 allowed"}},
		{"count too high", map[string]int{"a.go": 3, "c.go": 1}, nil, []string{"lower the entry to 2"}},
		{"stale entry", map[string]int{"a.go": 2, "c.go": 1, "gone.go": 1}, nil, []string{`"gone.go" isn't a file`}},
		{"exception", map[string]int{"a.go": 2}, map[string]string{"c.go": "needs it"}, nil},
		{"exception without reason", map[string]int{"a.go": 2}, map[string]string{"c.go": " "}, []string{"has no reason"}},
		{"exception no longer needed", map[string]int{"a.go": 2, "c.go": 1}, map[string]string{"b.go": "needs it"}, []string{"b.go now follows this rule"}},
		{"both lists", map[string]int{"a.go": 2, "c.go": 1}, map[string]string{"c.go": "needs it"}, []string{"both an exception and allowlisted"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r.exceptions = tc.exceptions
			got := sourceRuleFailures(files, tc.allowlist, r)

			if len(got) != len(tc.want) {
				t.Fatalf("got %d failures, want %d: %q", len(got), len(tc.want), got)
			}
			for i, want := range tc.want {
				if !strings.Contains(got[i], want) {
					t.Errorf("failure %d = %q, want it to contain %q", i, got[i], want)
				}
			}
		})
	}
}
