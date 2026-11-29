package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/AlecAivazis/survey/v2/terminal"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/graphql"

	"github.com/superfly/flyctl/internal/command/root"
	"github.com/superfly/flyctl/internal/env"
	"github.com/superfly/flyctl/internal/flag/flagnames"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/prompt"
)

// errorEnvelope is the JSON error contract documented in docs/json-output.md.
// Fields may be added; existing ones must keep their name, type and meaning.
type errorEnvelope struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code        flyerr.Code `json:"code"`
	Message     string      `json:"message"`
	Description string      `json:"description,omitempty"`
	Suggestion  string      `json:"suggestion,omitempty"`
	DocURL      string      `json:"doc_url,omitempty"`
	RequestID   string      `json:"request_id,omitempty"`
	TraceID     string      `json:"trace_id,omitempty"`
	HTTPStatus  int         `json:"http_status,omitempty"`
	Retryable   bool        `json:"retryable"`
}

// usageError marks errors cobra raises for bad flags or unknown commands.
type usageError struct{ error }

func (e usageError) Unwrap() error        { return e.error }
func (usageError) ErrorCode() flyerr.Code { return flyerr.CodeUsage }

// newFlagErrorFunc tags flag parse errors as usage errors. In JSON mode it
// also stops cobra from printing the usage block, which goes to stdout.
//
// Cobra parses flags before it notices a group was given a subcommand it
// doesn't have, so `fly apps bogus --json` would fail on --json, a flag the
// apps group doesn't define. Report the unknown subcommand instead.
func newFlagErrorFunc(args []string) func(*cobra.Command, error) error {
	return func(cmd *cobra.Command, err error) error {
		if env.IsTruthy("FLY_JSON") || jsonInArgs(cmd, args) {
			cmd.SilenceUsage = true
		}

		if root.IsHelpOnlyGroup(cmd) {
			if name := firstPositional(cmd, args); name != "" && name != "help" {
				// Match `fly apps bogus`, which prints no usage block.
				cmd.SilenceUsage = true

				return usageError{root.UnknownSubcommandError(cmd, name)}
			}
		}

		return usageError{err}
	}
}

// firstPositional returns the first argument after cmd's own path that isn't
// a flag or a flag's value, or "".
func firstPositional(cmd *cobra.Command, args []string) string {
	_, rest, err := cmd.Root().Find(args)
	if err != nil {
		return ""
	}

	for i := 0; i < len(rest); i++ {
		a := rest[i]
		switch {
		case a == "--":
			return ""
		case strings.HasPrefix(a, "--"):
			if !strings.Contains(a, "=") && takesValue(cmd.Flags().Lookup(a[2:])) {
				i++
			}
		case strings.HasPrefix(a, "-") && len(a) > 1:
			if len(a) == 2 && takesValue(cmd.Flags().ShorthandLookup(a[1:])) {
				i++
			}
		default:
			return a
		}
	}

	return ""
}

func takesValue(f *pflag.Flag) bool {
	return f != nil && f.NoOptDefVal == ""
}

var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

func stripANSI(s string) string {
	return strings.TrimSpace(ansiEscape.ReplaceAllString(s, ""))
}

// newErrorEnvelope builds the envelope for err.
func newErrorEnvelope(err error) errorEnvelope {
	status := httpStatus(err)
	code := classify(err, status)

	body := errorBody{
		Code:       code,
		Message:    stripANSI(err.Error()),
		Suggestion: stripANSI(flyerr.GetErrorSuggestion(err)),
		DocURL:     flyerr.GetErrorDocUrl(err),
		RequestID:  flaps.GetErrorRequestID(err),
		HTTPStatus: status,
		Retryable:  retryable(code),
	}

	if d := stripANSI(flyerr.GetErrorDescription(err)); d != body.Message {
		body.Description = d
	}

	if id := flaps.GetErrorTraceID(err); isValidTraceID(id) {
		body.TraceID = id
	}

	return errorEnvelope{Error: body}
}

// writeErrorEnvelope writes the envelope as one compact line.
func writeErrorEnvelope(w io.Writer, err error) {
	b, mErr := json.Marshal(newErrorEnvelope(err))
	if mErr != nil {
		// Can't happen with these field types; fall back to something parseable.
		b = []byte(`{"error":{"code":"error","message":"failed to encode error","retryable":false}}`)
	}

	_, _ = w.Write(append(b, '\n'))
}

// classify picks the error's Code. An explicit flyerr.WithCode wins; after
// that, well-known sentinels; then the HTTP status of a failed API call.
func classify(err error, status int) flyerr.Code {
	if code := flyerr.GetErrorCode(err); code != "" {
		return code
	}

	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return flyerr.CodeTimeout
	case errors.Is(err, context.Canceled), errors.Is(err, terminal.InterruptErr), errors.Is(err, flyerr.ErrAbort):
		return flyerr.CodeCanceled
	case prompt.IsNonInteractive(err):
		return flyerr.CodeNeedsInput
	case errors.Is(err, fly.ErrNoAuthToken):
		return flyerr.CodeUnauthenticated
	case errors.Is(err, fly.ErrNotFound):
		return flyerr.CodeNotFound
	}

	var gqlErr *graphql.GraphQLError
	if errors.As(err, &gqlErr) {
		switch gqlErr.Extensions.Code {
		case "UNCHANGED":
			return flyerr.CodeUnchanged
		case "UNAUTHORIZED", "UNAUTHENTICATED":
			return flyerr.CodeUnauthenticated
		case "FORBIDDEN":
			return flyerr.CodeForbidden
		case "NOT_FOUND":
			return flyerr.CodeNotFound
		}
	}

	switch {
	case status == http.StatusUnauthorized:
		return flyerr.CodeUnauthenticated
	case status == http.StatusForbidden:
		return flyerr.CodeForbidden
	case status == http.StatusNotFound, status == http.StatusGone:
		return flyerr.CodeNotFound
	case status == http.StatusConflict:
		return flyerr.CodeConflict
	case status == http.StatusTooManyRequests:
		return flyerr.CodeRateLimited
	case status >= 500:
		return flyerr.CodeServerError
	}

	return flyerr.CodeError
}

// httpStatus returns the HTTP status of the API call behind err, or 0.
func httpStatus(err error) int {
	var ferr *flaps.FlapsError
	if errors.As(err, &ferr) && ferr.ResponseStatusCode != 0 {
		return ferr.ResponseStatusCode
	}

	var apiErr *fly.ApiError
	if errors.As(err, &apiErr) {
		return apiErr.Status
	}

	return 0
}

func retryable(code flyerr.Code) bool {
	switch code {
	case flyerr.CodeTimeout, flyerr.CodeRateLimited, flyerr.CodeServerError:
		return true
	}

	return false
}

// jsonErrorsWanted reports whether the failed command was asked for JSON
// output, and so should get the error envelope instead of human text.
//
// It runs after the command returned, so the command's config may never have
// been loaded (an unknown command or a bad flag fails before preparers run).
// In that case it falls back to scanning the raw arguments.
func jsonErrorsWanted(cmd *cobra.Command, args []string, err error) bool {
	if env.IsTruthy("FLY_JSON") {
		return true
	}

	// A flag parse error stops before later flags are read, so `--bogus -j`
	// never sets -j: trust the raw arguments instead.
	var uerr usageError
	if cmd != nil && cmd.Flags().Parsed() && !errors.As(err, &uerr) {
		// config.applyFlags treats any flag named "json" as JSON output, but some
		// commands (launch, config save) use --json to pick a file format. Only the
		// shared flag.JSONOutput() flag, which carries the -j shorthand, means
		// JSON output here.
		f := cmd.Flags().Lookup(flagnames.JSONOutput)

		return f != nil && f.Shorthand == "j" && f.Value.String() == "true"
	}

	return jsonInArgs(cmd, args)
}

// jsonInArgs reports whether the raw arguments ask for JSON output. Some
// commands (launch, config save) define their own --json that picks a file
// format; on those, --json doesn't count.
func jsonInArgs(cmd *cobra.Command, args []string) bool {
	longMeansJSON, shortMeansJSON := true, true
	if cmd != nil {
		if f := cmd.Flags().Lookup(flagnames.JSONOutput); f != nil && f.Shorthand != "j" {
			longMeansJSON = false
		}
		if f := cmd.Flags().ShorthandLookup("j"); f != nil && f.Name != flagnames.JSONOutput {
			shortMeansJSON = false
		}
	}

	for _, a := range args {
		if a == "--" {
			break
		}

		switch a {
		case "--json", "--json=true":
			if longMeansJSON {
				return true
			}
		case "-j":
			if shortMeansJSON {
				return true
			}
		}
	}

	return false
}
