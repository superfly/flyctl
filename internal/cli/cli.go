// Package cli implements the command line interface.
package cli

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"io"
	"os"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/AlecAivazis/survey/v2/terminal"
	"github.com/MakeNowJust/heredoc/v2"
	"github.com/kr/text"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	clientsignals "github.com/superfly/client-signals/go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/env"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagnames"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/metrics"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/sentry"
	"github.com/superfly/flyctl/internal/task"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/term"

	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/graphql"

	"github.com/superfly/flyctl/internal/httptracing"
	"github.com/superfly/flyctl/internal/logger"

	term2 "github.com/superfly/flyctl/terminal"

	"github.com/superfly/flyctl/internal/command/launch/plan"
	"github.com/superfly/flyctl/internal/command/root"
	tracecmd "github.com/superfly/flyctl/internal/command/trace"
)

// Run runs the command line interface with the given arguments and reports the
// exit code the application should exit with.
func Run(ctx context.Context, io *iostreams.IOStreams, args ...string) int {
	setNeverPromptFromEnv(io)
	tagsFor := runTagsFor(io)
	sentry.SetRunTags(func() map[string]string {
		return tagsFor(clientsignals.DetectOnce())
	})
	ctx = iostreams.NewContext(ctx, io)

	err := logger.InitLogFile()
	if err != nil {
		term2.Debugf("failed to initialize file logger: %s", err)
	} else {
		defer func() {
			err := logger.CloseLogFile()
			if err != nil {
				term2.Debugf("failed to close file logger: %s", err)
			}
		}()
	}

	ctx = logger.NewContext(ctx, logger.FromEnv(io.ErrOut).AndLogToFile())
	// initialize the background task runner early so command preparers can start running stuff immediately
	ctx = task.NewWithContext(ctx)

	httptracing.Init()
	defer httptracing.Finish()

	cmd := root.New()
	cmd.SetOut(io.Out)
	cmd.SetErr(io.ErrOut)

	// Special case for the launch command, support `flyctl launch args -- [subargs]`
	// and `flyctl mcp wrap --mcp script -- [subargs]`
	// Where the arguments after `--` are passed to the scanner/dockerfile generator.
	// This isn't supported natively by cobra, so we have to manually split the args
	// See: https://github.com/spf13/cobra/issues/739
	if (len(args) > 0 && args[0] == "launch") || (len(args) > 2 && args[0] == "mcp" && args[1] == "wrap") {
		index := slices.Index(args, "--")
		if index >= 0 {
			ctx = flag.WithExtraArgs(ctx, args[index+1:])
			args = args[:index]
		}
	}

	args = normalizeLaunchDB(cmd, args)
	cmd.SetArgs(args)
	cmd.SilenceErrors = true

	// configure help templates and helpers
	cobra.AddTemplateFuncs(template.FuncMap{
		"wrapFlagUsages": wrapFlagUsages,
		"wrapText":       wrapText,
	})
	cmd.SetUsageTemplate(usageTemplate)
	cmd.SetHelpTemplate(helpTemplate)

	cs := io.ColorScheme()

	cmd, err = root.ExecuteContextC(ctx, cmd)

	var exitCodeErr *flyerr.ExitCodeError
	relayedExit := errors.As(err, &exitCodeErr)

	if cmd != nil {
		metrics.RecordCommandFinish(cmd, commandOutcome(err))
	}

	// shutdown background tasks, giving up to 5s for them to finish
	task.FromContext(ctx).ShutdownWithTimeout(5 * time.Second)

	var childExit *tracecmd.ExitError

	switch {
	case errors.As(err, &childExit):
		return childExit.Code
	case err == nil:
		return 0
	case relayedExit:
		// The command has already written its own output.
		return exitCodeErr.Code
	case errors.Is(err, context.Canceled), errors.Is(err, terminal.InterruptErr):
		return 127
	case errors.Is(err, context.DeadlineExceeded):
		printError(io, cs, cmd, err)

		return flyerr.ExitCodeDeadlineExceeded
	case isUnchangedError(err):
		// This means the deployment was a noop, which is noteworthy but not something we should
		// fail CI on. Print a warning and exit 0. Remove this once we're fully on Machines!
		printError(io, cs, cmd, err)

		return 0
	default:
		printError(io, cs, cmd, err)

		_, _, e := cmd.Find(args)
		if e != nil {
			fmt.Fprintf(io.ErrOut, "Run '%v --help' for usage.\n\n", cmd.CommandPath())
		}

		return 1
	}
}

// A bare --db means the default database, so pflag only accepts an explicit
// value with "=". Join an adjacent database type before pflag loses its position.
func normalizeLaunchDB(rootCmd *cobra.Command, args []string) []string {
	if !slices.Contains(args, "--db") {
		return args
	}
	cmd, _, err := rootCmd.Find(args)
	if err != nil || cmd.Parent() != rootCmd || cmd.Name() != "launch" {
		return args
	}

	flags := pflag.NewFlagSet("launch", pflag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.AddFlagSet(cmd.Flags())

	var out []string
	start := 0
	for i, arg := range args {
		if arg == "--" {
			break
		}
		if arg != "--db" || i+1 == len(args) {
			continue
		}
		db, _ := plan.NormalizeDBFlag(args[i+1])
		if db != "mpg" && db != "upg" {
			continue
		}
		// Check the prefix without setting any flags. In `--name --db mpg`,
		// for example, --db is the value of --name.
		if err := flags.ParseAll(args[start:i], func(*pflag.Flag, string) error { return nil }); err != nil {
			return args
		}
		// The first pair must follow the launch command itself.
		if start == 0 && !slices.Equal(flags.Args(), []string{"launch"}) {
			return args
		}
		out = append(out, args[start:i]...)
		out = append(out, "--db="+args[i+1])
		start = i + 2
	}
	if start == 0 {
		return args
	}

	return append(out, args[start:]...)
}

// commandOutcome says how a command ended for its stats. A command that
// relays another process's exit status worked, whatever that status was.
func commandOutcome(err error) metrics.Outcome {
	var exitCodeErr *flyerr.ExitCodeError
	var childExit *tracecmd.ExitError

	switch {
	case err == nil:
		return metrics.OutcomeOK
	case errors.As(err, &exitCodeErr), errors.As(err, &childExit):
		return metrics.OutcomeRelayedExit
	case errors.Is(err, context.Canceled), errors.Is(err, terminal.InterruptErr):
		return metrics.OutcomeInterrupted
	default:
		return metrics.OutcomeError
	}
}

// isUnchangedError returns true if the error returned is an UNCHANGED GraphQL error.
// Remove this once we're fully on Machines!
func isUnchangedError(err error) bool {
	var gqlErr *graphql.GraphQLError

	if errors.As(err, &gqlErr) {
		return gqlErr.Extensions.Code == "UNCHANGED"
	}

	return false
}

func isValidTraceID(id string) bool {
	t, err := trace.TraceIDFromHex(id)
	if err != nil {
		return false
	}

	return t.IsValid()
}

func printError(io *iostreams.IOStreams, cs *iostreams.ColorScheme, cmd *cobra.Command, err error) {
	if cmd != nil && env.IS_GH_ACTION() && env.IsTruthy("FLY_GHA_ERROR_ANNOTATION") {
		printGHAErrorAnnotation(cmd, err)
	}

	var requestId, traceID string

	if requestId = flaps.GetErrorRequestID(err); requestId != "" {
		requestId = fmt.Sprintf(" (Request ID: %s)", requestId)
	}

	traceID = flaps.GetErrorTraceID(err)
	if isValidTraceID(traceID) {
		traceID = fmt.Sprintf(" (Trace ID: %s)", traceID)
	} else {
		traceID = ""
	}

	fmt.Fprint(io.ErrOut, cs.Red("Error: "), err.Error(), requestId, traceID, "\n")

	if description := flyerr.GetErrorDescription(err); description != "" && err.Error() != description {
		fmt.Fprintln(io.ErrOut, description)
		fmt.Fprintln(io.ErrOut)
	}

	if suggestion := flyerr.GetErrorSuggestion(err); suggestion != "" {
		fmt.Fprintln(io.ErrOut, suggestion)
		fmt.Fprintln(io.ErrOut)
	}

	if suggestion := nonInteractiveSuggestion(cmd, err); suggestion != "" {
		fmt.Fprintln(io.ErrOut, suggestion)
		fmt.Fprintln(io.ErrOut)
	}

	// nonInteractiveSuggestion already explains the agent case, and an error
	// with its own suggestion explains itself: its generic "pass a flag or
	// --yes" advice wouldn't fit. fly status --watch names the agent marker
	// and FLY_NO_PROMPT=0 in its suggestion.
	if note := agentPromptNote(); note != "" && isPromptError(err) && nonInteractiveSuggestion(cmd, err) == "" && flyerr.GetErrorSuggestion(err) == "" {
		fmt.Fprintln(io.ErrOut, wrapKeepingCode(note, 80))
		fmt.Fprintln(io.ErrOut)
	}

	if docURL := flyerr.GetErrorDocUrl(err); docURL != "" {
		fmt.Fprintln(io.ErrOut, "View more information at ", docURL)
		fmt.Fprintln(io.ErrOut)
	}

	if cmd != nil {
		if bool, err := cmd.Flags().GetBool(flagnames.Debug); err == nil && bool {
			fmt.Fprintf(io.ErrOut, "Stacktrace:\n%s\n", debug.Stack())
		}
	}
}

// nonInteractiveSuggestion says what to do when a command stopped at a prompt
// it couldn't show, because there's no terminal or FLY_NO_PROMPT is set. The
// error alone ("prompt: non interactive") doesn't tell a script or coding
// agent which flag to pass instead.
func nonInteractiveSuggestion(cmd *cobra.Command, err error) string {
	// A prompt.NonInteractiveError already says what to pass.
	var explained prompt.NonInteractiveError
	if !prompt.IsNonInteractive(err) || errors.As(err, &explained) || flyerr.GetErrorSuggestion(err) != "" {
		return ""
	}

	help := "--help"
	if cmd != nil {
		help = cmd.CommandPath() + " --help"
	}

	msg := fmt.Sprintf("This command needed an answer to a prompt, but %s. "+
		"Pass the value as an argument or flag instead (see `%s`). Most confirmations can be skipped with `--yes`.", promptsOffReason(), help)
	if optOut := agentPromptOptOut(); optOut != "" {
		msg += " " + optOut
	}

	return wrapKeepingCode(msg, 80)
}

// notInteractivePhrases are how commands that check for a terminal themselves,
// rather than through internal/prompt, say they needed one.
var notInteractivePhrases = []string{
	"when not running interactively",
	"for non-interactive sessions",
}

// isPromptError reports whether err came from a prompt that couldn't be shown,
// or from a command that needed a terminal.
func isPromptError(err error) bool {
	if prompt.IsNonInteractive(err) {
		return true
	}

	msg := err.Error()
	for _, phrase := range notInteractivePhrases {
		if strings.Contains(msg, phrase) {
			return true
		}
	}

	return false
}

func printGHAErrorAnnotation(cmd *cobra.Command, err error) {
	errMsg := err.Error()
	if requestId := flaps.GetErrorRequestID(err); requestId != "" {
		errMsg += " (Request ID: " + requestId + ")"
	}

	if description := flyerr.GetErrorDescription(err); description != "" && err.Error() != description {
		errMsg += "\n" + description
	}

	// GHA annotation messages don't support multiple lines. replace \n with a symbol to prevent losing output
	//
	errMsg = strings.ReplaceAll(errMsg, "\n", "⏎")

	fmt.Printf("::error title=flyctl error::%s\n", errMsg)
}

// TODO: remove this once generation of the docs has been refactored.
func NewRootCommand() *cobra.Command {
	return root.New()
}

func wrapFlagUsages(cmd *pflag.FlagSet) string {
	width := helpWidth()

	return cmd.FlagUsagesWrapped(width - 1)
}

func wrapText(s string) string {
	return wrapParagraphs(heredoc.Doc(s), helpWidth()-1)
}

// wrapParagraphs reflows each blank-line-separated paragraph of s to width,
// keeping the blank lines between them. A paragraph with a line that is
// indented or starts like a list item is laid out line by line instead:
// list items longer than width wrap with a hanging indent under the item
// text, other indented lines (code, commands, tables) are never wrapped so
// they stay copyable, and other lines wrap normally.
func wrapParagraphs(s string, width int) string {
	var out []string
	for _, para := range paragraphBreak.Split(strings.TrimSpace(s), -1) {
		para = strings.Trim(para, "\n")
		if para == "" {
			continue
		}

		lines := strings.Split(para, "\n")
		if !isLineBased(lines) {
			out = append(out, wrapKeepingCode(para, width))
			continue
		}

		for i, line := range lines {
			lines[i] = wrapLine(line, width)
		}
		out = append(out, strings.Join(lines, "\n"))
	}

	return strings.Join(out, "\n\n")
}

// wrapLine lays out one line of a line-based paragraph.
func wrapLine(line string, width int) string {
	if len(line) <= width {
		return line
	}

	if marker := listItem.FindString(line); marker != "" {
		hang := strings.Repeat(" ", len(marker))
		body := wrapKeepingCode(line[len(marker):], width-len(marker))

		return marker + strings.ReplaceAll(body, "\n", "\n"+hang)
	}

	if isIndented(line) {
		return line
	}

	return wrapKeepingCode(line, width)
}

// codeSpace stands in for a space inside a `code span` while wrapping, so the
// span is never split across lines and stays copyable. It is one byte, like a
// space, because text.Wrap measures lines in bytes.
const codeSpace = "\x1f"

// wrapKeepingCode wraps s like text.Wrap, but keeps each `code span` on one
// line.
//
// If s has an odd number of backticks, it is wrapped plainly instead, so a
// missing closing backtick can't stop the rest of the paragraph wrapping.
func wrapKeepingCode(s string, width int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if strings.Count(s, "`")%2 != 0 {
		return text.Wrap(s, width)
	}

	var b strings.Builder
	inCode := false
	for _, r := range s {
		switch {
		case r == '`':
			inCode = !inCode
		case r == ' ' && inCode:
			b.WriteString(codeSpace)

			continue
		}
		b.WriteRune(r)
	}

	return strings.ReplaceAll(text.Wrap(b.String(), width), codeSpace, " ")
}

var (
	paragraphBreak = regexp.MustCompile(`\n[ \t]*\n`)
	listItem       = regexp.MustCompile(`^[ \t]*(?:[-*•]|\d+[.)])[ \t]+`)
)

func isIndented(line string) bool {
	return strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")
}

func isLineBased(lines []string) bool {
	for _, line := range lines {
		if isIndented(line) || listItem.MatchString(line) {
			return true
		}
	}

	return false
}

func helpWidth() int {
	fd := int(os.Stdout.Fd())
	width := 80

	// Get the terminal width and dynamically set
	termWidth, _, err := term.GetSize(fd)
	if err == nil {
		width = termWidth
	}

	return min(120, width)
}

// identical to the default cobra help template, but utilizes wrapText
// https://github.com/spf13/cobra/blob/fd865a44e3c48afeb6a6dbddadb8a5519173e029/command.go#L580-L582
const helpTemplate = `{{with (or .Long .Short)}}{{. | trimTrailingWhitespaces | wrapText}}

{{end}}{{if or .Runnable .HasSubCommands}}{{.UsageString}}{{end}}`

// identical to the default cobra usage template, but utilizes wrapFlagUsages
// https://github.com/spf13/cobra/blob/fd865a44e3c48afeb6a6dbddadb8a5519173e029/command.go#L539-L568
const usageTemplate = `Usage:{{if .Runnable}}
  {{.UseLine}}{{end}}{{if .HasAvailableSubCommands}}
  {{.CommandPath}} [command]{{end}}{{if gt (len .Aliases) 0}}

Aliases:
  {{.NameAndAliases}}{{end}}{{if .HasExample}}

Examples:
{{.Example}}{{end}}{{if .HasAvailableSubCommands}}{{$cmds := .Commands}}{{if eq (len .Groups) 0}}

Available Commands:{{range $cmds}}{{if (or .IsAvailableCommand (eq .Name "help"))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{else}}{{range $group := .Groups}}

{{.Title}}{{range $cmds}}{{if (and (eq .GroupID $group.ID) (or .IsAvailableCommand (eq .Name "help")))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{end}}{{if not .AllChildCommandsHaveGroup}}

Additional Commands:{{range $cmds}}{{if (and (eq .GroupID "") (or .IsAvailableCommand (eq .Name "help")))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{end}}{{end}}{{end}}{{if .HasAvailableLocalFlags}}

Flags:
{{wrapFlagUsages .LocalFlags | trimTrailingWhitespaces}}{{end}}{{if .HasAvailableInheritedFlags}}

Global Flags:
{{wrapFlagUsages .InheritedFlags | trimTrailingWhitespaces}}{{end}}{{if .HasHelpSubCommands}}

Additional help topics:{{range .Commands}}{{if .IsAdditionalHelpTopicCommand}}
  {{rpad .CommandPath .CommandPathPadding}} {{.Short}}{{end}}{{end}}{{end}}{{if .HasAvailableSubCommands}}

Use "{{.CommandPath}} [command] --help" for more information about a command.{{end}}
`
