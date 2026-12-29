package root

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag/flagnames"
)

// These tests walk the whole command tree and check rules every command must
// follow, so a new command can't quietly break them. Commands that break a
// rule today are listed in tree_allowlist_test.go. Fix a command, then delete
// its entry: an entry for a command that now passes fails the test, so the
// lists only shrink.

// visibleCommand is a non-hidden, non-deprecated command, keyed by its path
// without the root name (e.g. "machine destroy").
type visibleCommand struct {
	path string
	cmd  *cobra.Command
}

// rootCmd and tree, its visible commands, are built once in TestMain.
var (
	rootCmd *cobra.Command
	tree    []visibleCommand
)

// TestMain builds the command tree once, with HOME and FLY_CONFIG_DIR pointed
// at a temporary directory: root.New loads config from disk, and the tests
// must neither read nor write the developer's real ~/.fly.
func TestMain(m *testing.M) {
	os.Exit(func() int {
		dir, err := os.MkdirTemp("", "flyctl-tree-test")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer os.RemoveAll(dir)

		os.Setenv("HOME", dir)
		os.Setenv("FLY_CONFIG_DIR", dir+"/.fly")

		rootCmd = New()
		tree = walkTree(rootCmd)

		return m.Run()
	}())
}

func walkTree(root *cobra.Command) []visibleCommand {
	var out []visibleCommand
	var walk func(c *cobra.Command, hiddenParent bool)
	walk = func(c *cobra.Command, hiddenParent bool) {
		hidden := hiddenParent || c.Hidden || c.Deprecated != ""
		if c != root && !hidden && c.Name() != "help" && c.Name() != "completion" {
			path := strings.TrimPrefix(c.CommandPath(), root.Name()+" ")
			out = append(out, visibleCommand{path: path, cmd: c})
		}
		for _, sub := range c.Commands() {
			walk(sub, hidden)
		}
	}
	walk(root, false)

	return out
}

func visibleCommands(t *testing.T) []visibleCommand {
	t.Helper()

	if len(tree) < 100 {
		t.Fatalf("walked only %d commands; the tree walk is broken", len(tree))
	}

	return tree
}

// rule is one check over the command tree. inScope picks the commands the
// rule applies to (nil means every visible command); problem says what a
// command in scope has to change to follow the rule, or returns "" if it
// already does. exceptions are commands the rule deliberately doesn't hold
// for, each with the reason, such as an interactive session that has no
// result to print as JSON. Unlike the allowlists, they aren't expected to
// shrink.
type rule struct {
	inScope    func(c *cobra.Command) bool
	problem    func(c *cobra.Command) string
	exceptions map[string]string
}

// checkRule reports ruleFailures as test errors.
func checkRule(t *testing.T, allowlist []string, r rule) {
	t.Helper()

	for _, failure := range ruleFailures(visibleCommands(t), allowlist, r) {
		t.Error(failure)
	}
}

// ruleFailures compares the commands that break r with its exceptions and
// allowlist. A failing command in neither fails, and so does an entry for a
// command that now passes, is out of the rule's scope, or no longer exists.
func ruleFailures(cmds []visibleCommand, allowlist []string, r rule) []string {
	var failures, newFailures []string

	allowed := map[string]bool{}
	for _, p := range allowlist {
		if allowed[p] {
			failures = append(failures, fmt.Sprintf("allowlist lists %q twice", p))
		}
		allowed[p] = true
	}

	for p, reason := range r.exceptions {
		if strings.TrimSpace(reason) == "" {
			failures = append(failures, fmt.Sprintf("exception %q has no reason: say why the rule doesn't apply", p))
		}
		if allowed[p] {
			failures = append(failures, fmt.Sprintf("%q is both an exception and allowlisted: keep one", p))
		}
	}

	visible := map[string]bool{}
	for _, vc := range cmds {
		visible[vc.path] = true
		_, excepted := r.exceptions[vc.path]

		if r.inScope != nil && !r.inScope(vc.cmd) {
			if allowed[vc.path] || excepted {
				failures = append(failures, fmt.Sprintf("%q is listed but this rule no longer applies to it: check the change that moved it out of scope still meets the rule's intent, then delete the entry", vc.path))
			}
			continue
		}

		problem := r.problem(vc.cmd)
		switch {
		case problem != "" && !allowed[vc.path] && !excepted:
			newFailures = append(newFailures, fmt.Sprintf("%q: %s (or, if the rule really doesn't fit this command, add it to the rule's exceptions with the reason)", vc.path, problem))
		case problem == "" && allowed[vc.path]:
			failures = append(failures, fmt.Sprintf("%q now passes this rule: delete it from the allowlist", vc.path))
		case problem == "" && excepted:
			failures = append(failures, fmt.Sprintf("%q now passes this rule: delete its exception", vc.path))
		}
	}

	for p := range allowed {
		if !visible[p] {
			failures = append(failures, fmt.Sprintf("allowlist entry %q is not a visible command: delete it", p))
		}
	}
	for p := range r.exceptions {
		if !visible[p] {
			failures = append(failures, fmt.Sprintf("exception %q is not a visible command: delete it", p))
		}
	}

	sort.Strings(failures)
	sort.Strings(newFailures)

	return append(failures, newFailures...)
}

func TestCommandTree_HasShortDescription(t *testing.T) {
	checkRule(t, nil, rule{problem: func(c *cobra.Command) string {
		if strings.TrimSpace(c.Short) == "" {
			return "add a Short"
		}

		return ""
	}})
}

var (
	urlPattern  = regexp.MustCompile(`https?://\S+`)
	wordPattern = regexp.MustCompile(`[a-z0-9]+(?:['’_-][a-z0-9]+)*`)
)

// words lowercases s and splits it into words, dropping punctuation and URLs.
// A contraction, a flag or a hyphenated word counts as one word.
func words(s string) []string {
	return wordPattern.FindAllString(urlPattern.ReplaceAllString(strings.ToLower(s), " "), -1)
}

// extraWords counts the words in long that aren't accounted for by short.
func extraWords(long, short string) int {
	inShort := map[string]int{}
	for _, w := range words(short) {
		inShort[w]++
	}

	extra := 0
	for _, w := range words(long) {
		if inShort[w] > 0 {
			inShort[w]--
		} else {
			extra++
		}
	}

	return extra
}

// minExtraLongWords is how many words a Long must add beyond its Short.
const minExtraLongWords = 8

// A Long that only restates Short gives an agent reading --help nothing more,
// so it must add at least a sentence of its own.
func TestCommandTree_HasLongDescription(t *testing.T) {
	checkRule(t, missingLongAllowlist, rule{problem: func(c *cobra.Command) string {
		if extra := extraWords(c.Long, c.Short); extra < minExtraLongWords {
			return fmt.Sprintf("Long adds %d words to Short, want at least %d (http:// and https:// URLs don't count)", extra, minExtraLongWords)
		}

		return ""
	}})

	// The tree holds root's subcommands, not root itself, and `fly --help`
	// is the first page people and agents read.
	if extra := extraWords(rootCmd.Long, rootCmd.Short); extra < minExtraLongWords {
		t.Errorf("root: Long adds %d words to Short, want at least %d", extra, minExtraLongWords)
	}
}

func TestExtraWords(t *testing.T) {
	const short = "Show the one and only status of a widget, in some detail"
	for _, tc := range []struct {
		name, long string
		want       int
	}{
		{"empty", "", 0},
		{"same words", "show the ONE and only status of a widget in some detail.", 0},
		{"short plus a link", short + "\n\nSee https://fly.io/docs/reference/configuration/#the-widget-section", 1},
		{"short plus a sentence", short + ". Widgets that don't exist are left out of --json output.", 10},
		{"mostly new", "Print its current state, size and region for each process group", 10},
		{"repeats a word of short", short + " status status", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := extraWords(tc.long, short); got != tc.want {
				t.Errorf("got %d, want %d", got, tc.want)
			}
		})
	}
}

// destructiveVerbs are words that, in the name or an alias of a command or of
// one of its parents, mark it as destroying or detaching something.
var destructiveVerbs = map[string]bool{
	"destroy": true, "delete": true, "remove": true, "rm": true,
	"revoke": true, "release": true, "unset": true, "reset": true,
	"kill": true, "detach": true, "clear": true, "purge": true, "prune": true,
}

func isDestructive(c *cobra.Command) bool {
	for ; c.HasParent(); c = c.Parent() {
		for _, name := range append([]string{c.Name()}, c.Aliases...) {
			for _, word := range strings.Split(name, "-") {
				if destructiveVerbs[word] {
					return true
				}
			}
		}
	}

	return false
}

// offersFlag reports whether c accepts the flag, from itself or a parent, and
// shows it in --help. It uses Flag rather than Flags().Lookup, which only sees
// a persistent flag once something else has made cobra merge it.
func offersFlag(c *cobra.Command, name string) bool {
	f := c.Flag(name)

	return f != nil && !f.Hidden && f.Deprecated == ""
}

// missingFlag returns the problem of not offering the flag, or "".
func missingFlag(c *cobra.Command, name string) string {
	if offersFlag(c, name) {
		return ""
	}

	return fmt.Sprintf("add a visible --%s flag", name)
}

// A destructive command must offer --yes, so scripts and agents can always
// pass it, whether or not the command prompts today.
func TestCommandTree_DestructiveCommandsHaveYes(t *testing.T) {
	checkRule(t, destructiveWithoutYesAllowlist, rule{
		inScope: func(c *cobra.Command) bool { return c.Runnable() && isDestructive(c) },
		problem: func(c *cobra.Command) string { return missingFlag(c, flagnames.Yes) },
	})
}

// Every command that does something itself, including a group that also runs
// on its own, should be able to return its result as JSON. A command tagged
// as streaming has no result, only a live stream, so it is out of scope.
func TestCommandTree_HasJSONOutput(t *testing.T) {
	checkRule(t, missingJSONAllowlist, rule{
		inScope:    func(c *cobra.Command) bool { return c.Runnable() && !command.IsStreamingCommand(c) },
		problem:    func(c *cobra.Command) string { return missingFlag(c, flagnames.JSONOutput) },
		exceptions: noJSONResultExceptions,
	})
}

// commandPath is c's path without the root's name, such as "machine list".
func commandPath(c *cobra.Command) string {
	return strings.TrimPrefix(c.CommandPath(), c.Root().Name()+" ")
}

// Every runnable command shows at least one example of itself in --help.
// Agents and people both learn a command fastest from a working invocation,
// such as the flags a script needs or the --json form.
func TestCommandTree_HasExamples(t *testing.T) {
	checkRule(t, missingExampleAllowlist, rule{
		inScope: func(c *cobra.Command) bool { return c.Runnable() },
		problem: func(c *cobra.Command) string {
			if strings.TrimSpace(c.Example) == "" {
				return "add an Example"
			}

			// Accept the command under its name or any alias.
			path := commandPath(c)
			parent := strings.TrimSuffix(path, c.Name())
			for _, name := range append([]string{c.Name()}, c.Aliases...) {
				if strings.Contains(c.Example, parent+name) {
					return ""
				}
			}

			return fmt.Sprintf("the Example doesn't run %q", path)
		},
	})
}

// mutatingVerbs are words that, as the name of a command or a hyphenated part
// of it, mark it as creating or changing something.
var mutatingVerbs = map[string]bool{
	"create": true, "add": true, "allocate": true, "attach": true, "clone": true,
	"deploy": true, "disable": true, "enable": true, "extend": true, "fork": true,
	"import": true, "launch": true, "move": true, "promote": true, "restart": true,
	"rotate": true, "run": true, "scale": true, "set": true, "start": true,
	"stop": true, "suspend": true, "update": true, "upgrade": true,
}

// localGroups only change the local machine: settings, the WireGuard agent,
// agent and MCP configuration, flyctl itself.
var localGroups = map[string]bool{
	"agent": true, "settings": true, "mcp": true, "skills": true, "version": true,
}

func isMutating(c *cobra.Command) bool {
	for _, word := range strings.Split(c.Name(), "-") {
		if mutatingVerbs[word] {
			return true
		}
	}

	return false
}

// A command that changes something on Fly.io offers --yes, as destructive
// ones must. Where it asks before acting (a charge, a restart), --yes is how a
// script or agent consents up front; where it doesn't ask yet, accepting --yes
// means callers can pass it everywhere, and a confirmation added later won't
// break them.
func TestCommandTree_MutatingCommandsHaveYes(t *testing.T) {
	checkRule(t, mutatingWithoutYesAllowlist, rule{
		inScope: func(c *cobra.Command) bool {
			return c.Runnable() && isMutating(c) && !isDestructive(c) &&
				!localGroups[strings.Fields(commandPath(c))[0]]
		},
		problem:    func(c *cobra.Command) string { return missingFlag(c, flagnames.Yes) },
		exceptions: mutatingWithoutYesExceptions,
	})
}

// outputFormatWords in a flag's description mean it picks an output format.
var outputFormatWords = regexp.MustCompile(`(?i)\b(json|yaml|toml|csv|table|output format)\b`)

// Machine-readable output is always --json. A second flag that also picks a
// format (--output json, --format yaml) splits the contract: agents learn one
// and the other behaves differently.
func TestCommandTree_OneOutputFormatFlag(t *testing.T) {
	checkRule(t, nil, rule{problem: func(c *cobra.Command) string {
		var bad []string
		c.LocalFlags().VisitAll(func(f *pflag.Flag) {
			switch f.Name {
			case "format", "output-format", "output", "out":
				if outputFormatWords.MatchString(f.Usage) {
					bad = append(bad, "--"+f.Name)
				}
			}
		})
		if len(bad) > 0 {
			return fmt.Sprintf("%s picks an output format: use --json (flag.JSONOutput) instead", strings.Join(bad, ", "))
		}

		return ""
	}})
}

// standardFlag is how a flag shared across many commands must be declared
// wherever it appears.
type standardFlag struct {
	typ, shorthand string
}

// standardFlags mean the same thing on every command that has them, so
// what someone learns on one command works on the others: the same type,
// and the same shorthand, which no other flag may use.
var standardFlags = map[string]standardFlag{
	flagnames.App:        {"string", "a"},
	flagnames.Org:        {"string", "o"},
	flagnames.Region:     {"string", "r"},
	"env":                {"stringArray", "e"},
	flagnames.JSONOutput: {"bool", "j"},
	flagnames.Yes:        {"bool", "y"},
	"quiet":              {"bool", "q"},
	// A duration, so --timeout 30s works everywhere rather than only where
	// the flag happens to take seconds.
	"timeout": {"duration", ""},
}

// nonStandardFlags returns the problem of c's own flags that break
// standardFlags, or "".
func nonStandardFlags(c *cobra.Command) string {
	shorthandOwner := map[string]string{}
	for name, sf := range standardFlags {
		if sf.shorthand != "" {
			shorthandOwner[sf.shorthand] = name
		}
	}

	var problems []string
	c.LocalFlags().VisitAll(func(f *pflag.Flag) {
		if f.Hidden || f.Deprecated != "" {
			return
		}
		if sf, ok := standardFlags[f.Name]; ok {
			if f.Value.Type() != sf.typ {
				problems = append(problems, fmt.Sprintf("--%s is a %s, want %s", f.Name, f.Value.Type(), sf.typ))
			}
			if f.Shorthand != sf.shorthand {
				problems = append(problems, fmt.Sprintf("--%s has shorthand %q, want %q", f.Name, f.Shorthand, sf.shorthand))
			}

			return
		}
		if owner, ok := shorthandOwner[f.Shorthand]; ok {
			problems = append(problems, fmt.Sprintf("--%s uses -%s, which is reserved for --%s", f.Name, f.Shorthand, owner))
		}
	})
	sort.Strings(problems)

	return strings.Join(problems, "; ")
}

func TestCommandTree_StandardFlagsAreUniform(t *testing.T) {
	checkRule(t, nonStandardFlagAllowlist, rule{problem: nonStandardFlags})

	// The tree leaves out the root command, so check the global flags here.
	if problem := nonStandardFlags(rootCmd); problem != "" {
		t.Errorf("global flags: %s", problem)
	}
}

var kebabCase = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// nonKebabFlags returns the problem of c's own flags with names that aren't
// kebab-case, or "".
func nonKebabFlags(c *cobra.Command) string {
	var names []string
	c.LocalFlags().VisitAll(func(f *pflag.Flag) {
		if !f.Hidden && f.Deprecated == "" && !kebabCase.MatchString(f.Name) {
			names = append(names, "--"+f.Name)
		}
	})
	if len(names) == 0 {
		return ""
	}

	return "rename to kebab-case: " + strings.Join(names, ", ")
}

func TestCommandTree_FlagNamesAreKebabCase(t *testing.T) {
	checkRule(t, nonKebabFlagAllowlist, rule{problem: nonKebabFlags})

	// The tree leaves out the root command, and a command's local flags leave
	// out those it inherits, so check the global flags here.
	if problem := nonKebabFlags(rootCmd); problem != "" {
		t.Errorf("global flags: %s", problem)
	}
}

// The rules must see a flag inherited from a parent, whichever test runs
// first, and must not be satisfied by a flag --help doesn't show.
func TestOffersFlag(t *testing.T) {
	build := func(change func(parent, child *cobra.Command)) *cobra.Command {
		parent, child := &cobra.Command{Use: "parent"}, &cobra.Command{Use: "child"}
		parent.AddCommand(child)
		change(parent, child)

		return child
	}

	for _, tc := range []struct {
		name   string
		want   bool
		change func(parent, child *cobra.Command)
	}{
		{"none", false, func(_, _ *cobra.Command) {}},
		{"own", true, func(_, child *cobra.Command) { child.Flags().Bool("json", false, "") }},
		{"inherited", true, func(parent, _ *cobra.Command) { parent.PersistentFlags().Bool("json", false, "") }},
		{"parent's own", false, func(parent, _ *cobra.Command) { parent.Flags().Bool("json", false, "") }},
		{"hidden", false, func(_, child *cobra.Command) {
			child.Flags().Bool("json", false, "")
			_ = child.Flags().MarkHidden("json")
		}},
		{"deprecated", false, func(_, child *cobra.Command) {
			child.Flags().Bool("json", false, "")
			_ = child.Flags().MarkDeprecated("json", "gone")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := offersFlag(build(tc.change), "json"); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsDestructiveCoversSubcommands(t *testing.T) {
	root, revoke := &cobra.Command{Use: "clear"}, &cobra.Command{Use: "revoke"}
	supplied, list := &cobra.Command{Use: "supplied"}, &cobra.Command{Use: "list"}
	root.AddCommand(revoke, list)
	revoke.AddCommand(supplied)

	if !isDestructive(supplied) {
		t.Error("a subcommand of revoke isn't destructive")
	}
	// The root's own name doesn't count.
	if isDestructive(list) {
		t.Error("list is destructive")
	}
}

// TestImportantCommandsFit checks that bare `fly` lists its starter commands
// within 80 columns: two spaces, the padded command path, a space, then the
// summary.
func TestImportantCommandsFit(t *testing.T) {
	rootCmd := New()
	for _, path := range importantCommands {
		c, _, err := rootCmd.Traverse(path)
		if err != nil {
			t.Fatalf("%v: %v", path, err)
		}
		if width := 2 + importantCommandWidth + 1 + len(c.Short); width > 80 {
			t.Errorf("%s: summary line is %d columns, want at most 80: %q", c.Name(), width, c.Short)
		}
	}
}

// The checker itself: allowlists only shrink, and exceptions need a reason
// and must still be needed.
func TestRuleFailures(t *testing.T) {
	root := &cobra.Command{Use: "fly"}
	cmds := []visibleCommand{}
	for _, name := range []string{"good", "bad", "other-bad"} {
		c := &cobra.Command{Use: name, Short: name, Run: func(*cobra.Command, []string) {}}
		root.AddCommand(c)
		cmds = append(cmds, visibleCommand{path: name, cmd: c})
	}

	base := rule{problem: func(c *cobra.Command) string {
		if strings.Contains(c.Name(), "bad") {
			return "fix it"
		}

		return ""
	}}

	cases := []struct {
		name       string
		allowlist  []string
		exceptions map[string]string
		inScope    func(*cobra.Command) bool
		want       []string // substrings, one per expected failure
	}{
		{name: "all listed", allowlist: []string{"bad", "other-bad"}},
		{name: "new failure", allowlist: []string{"bad"}, want: []string{`"other-bad": fix it`}},
		{name: "fixed command still listed", allowlist: []string{"bad", "other-bad", "good"}, want: []string{`"good" now passes`}},
		{name: "listed twice", allowlist: []string{"bad", "bad", "other-bad"}, want: []string{"twice"}},
		{name: "gone command", allowlist: []string{"bad", "other-bad", "gone"}, want: []string{`"gone" is not a visible command`}},
		{name: "exception", allowlist: []string{"bad"}, exceptions: map[string]string{"other-bad": "can't"}},
		{name: "exception without reason", allowlist: []string{"bad"}, exceptions: map[string]string{"other-bad": ""}, want: []string{"has no reason"}},
		{name: "exception that passes", allowlist: []string{"bad", "other-bad"}, exceptions: map[string]string{"good": "can't"}, want: []string{"delete its exception"}},
		{name: "in both lists", allowlist: []string{"bad", "other-bad"}, exceptions: map[string]string{"bad": "can't"}, want: []string{"both an exception and allowlisted"}},
		{
			name: "listed but out of scope", allowlist: []string{"bad", "other-bad"},
			inScope: func(c *cobra.Command) bool { return c.Name() != "bad" },
			want:    []string{`"bad" is listed but this rule no longer applies`},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := base
			r.exceptions = tc.exceptions
			r.inScope = tc.inScope

			got := ruleFailures(cmds, tc.allowlist, r)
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

// These shorthands predate the shared flag rules. Keep scripts working even
// where a shorthand has different meanings in different command families.
func TestCommandTree_LegacyShorthands(t *testing.T) {
	for path, pairs := range map[string]map[string]string{
		"sprites file push":    {"r": "recursive", "s": "sprite"},
		"sprites file pull":    {"r": "recursive", "s": "sprite"},
		"ssh console":          {"s": "select"},
		"proxy":                {"s": "select"},
		"logs":                 {"s": "select"},
		"mpg users create":     {"r": "role"},
		"mpg users set-role":   {"r": "role"},
		"postgres events list": {"o": "all", "e": "event"},
	} {
		cmd, rest, err := rootCmd.Find(strings.Fields(path))
		if err != nil || len(rest) != 0 {
			t.Fatalf("%s: %v, remaining args %v", path, err, rest)
		}
		for short, long := range pairs {
			if f := cmd.Flags().ShorthandLookup(short); f == nil || f.Name != long {
				t.Errorf("%s: -%s should still mean --%s", path, short, long)
			}
		}
	}
}
