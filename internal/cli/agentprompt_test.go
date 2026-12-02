package cli

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/iostreams"
)

// clearAgentMarkers empties every agent marker, so a test behaves the same
// whether or not it runs under a coding agent.
func clearAgentMarkers(t *testing.T) {
	t.Helper()

	for _, m := range agentPromptMarkers {
		t.Setenv(m.env, "")
	}

	t.Cleanup(func() { promptsOffForAgent = "" })
}

func ttyStreams() *iostreams.IOStreams {
	ios, _, _, _ := iostreams.Test()
	ios.SetStdinTTY(true)
	ios.SetStdoutTTY(true)

	return ios
}

func TestAgentTurnsPromptsOff(t *testing.T) {
	for _, tc := range []struct {
		name        string
		env         map[string]string
		interactive bool
		marker      string
	}{
		{name: "no agent", interactive: true},
		{name: "claude code", env: map[string]string{"CLAUDECODE": "1"}, marker: "CLAUDECODE"},
		{name: "cursor agent", env: map[string]string{"CURSOR_AGENT": "1"}, marker: "CURSOR_AGENT"},
		{name: "codex", env: map[string]string{"CODEX_SANDBOX": "seatbelt"}, marker: "CODEX_SANDBOX"},
		{name: "self-declared", env: map[string]string{"FLY_INVOKED_BY": "my-agent"}, marker: "FLY_INVOKED_BY"},
		{name: "wrong value", env: map[string]string{"CLAUDECODE": "0", "GROK_AGENT": "custom"}, interactive: true},
		{name: "agent, prompts kept on", env: map[string]string{"CLAUDECODE": "1", "FLY_NO_PROMPT": "0"}, interactive: true},
		{name: "agent, prompts kept on with false", env: map[string]string{"CURSOR_AGENT": "1", "FLY_NO_PROMPT": "false"}, interactive: true},
		{name: "agent and FLY_NO_PROMPT=1", env: map[string]string{"CLAUDECODE": "1", "FLY_NO_PROMPT": "1"}},
		{name: "unrecognized FLY_NO_PROMPT value", env: map[string]string{"CLAUDECODE": "1", "FLY_NO_PROMPT": "maybe"}, marker: "CLAUDECODE"},
		{name: "FLY_NO_PROMPT=yes", env: map[string]string{"FLY_NO_PROMPT": "yes"}},
		{name: "agent and FLY_NO_PROMPT=on", env: map[string]string{"CLAUDECODE": "1", "FLY_NO_PROMPT": "on"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearAgentMarkers(t)
			t.Setenv("FLY_NO_PROMPT", "")

			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			ios := ttyStreams()
			setNeverPromptFromEnv(ios)

			assert.Equal(t, tc.interactive, ios.IsInteractive())
			assert.Equal(t, tc.marker, promptsOffForAgent)
		})
	}
}

// Markers that also turn up in a person's own terminal must not turn prompts
// off: a misdetected person would lose confirmations.
func TestHumanTerminalMarkersKeepPrompts(t *testing.T) {
	for k, v := range map[string]string{
		"CURSOR_TRACE_ID":   "abc123",
		"REPL_ID":           "repl",
		"TERM_PROGRAM":      "kiro",
		"KILO_PLATFORM":     "vscode",
		"AGENT":             "amp",
		"COPILOT_MODEL":     "gpt",
		"COPILOT_ALLOW_ALL": "1",
	} {
		t.Run(k, func(t *testing.T) {
			clearAgentMarkers(t)
			t.Setenv("FLY_NO_PROMPT", "")
			t.Setenv(k, v)

			ios := ttyStreams()
			setNeverPromptFromEnv(ios)

			assert.True(t, ios.IsInteractive())
		})
	}
}

func TestAgentPromptNote(t *testing.T) {
	clearAgentMarkers(t)
	t.Setenv("FLY_NO_PROMPT", "")
	t.Setenv("CLAUDECODE", "1")

	setNeverPromptFromEnv(ttyStreams())

	for _, tc := range []struct {
		err  error
		note bool
	}{
		{err: prompt.NonInteractiveError("can't ask \"Destroy?\" when not running interactively"), note: true},
		{err: fmt.Errorf("selecting: %w", prompt.ErrNonInteractive), note: true},
		{err: errors.New("a machine ID must be specified when not running interactively"), note: true},
		{err: errors.New("app not found")},
	} {
		ios, _, _, errOut := iostreams.Test()
		printError(ios, ios.ColorScheme(), nil, tc.err)

		got := strings.Contains(errOut.String(), "FLY_NO_PROMPT=0")
		assert.Equal(t, tc.note, got, "%v:\n%s", tc.err, errOut.String())
		if tc.note {
			assert.Contains(t, strings.Join(strings.Fields(errOut.String()), " "), "CLAUDECODE is set")
		}
	}
}

func TestNoAgentNoteWhenUserTurnedPromptsOff(t *testing.T) {
	clearAgentMarkers(t)
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("FLY_NO_PROMPT", "1")

	setNeverPromptFromEnv(ttyStreams())

	ios, _, _, errOut := iostreams.Test()
	printError(ios, ios.ColorScheme(), nil, prompt.NonInteractiveError("can't ask \"x\" when not running interactively"))

	assert.NotContains(t, errOut.String(), "FLY_NO_PROMPT=0")
}

// Without a terminal prompts are off anyway, so the agent marker isn't the
// reason and the error mustn't suggest FLY_NO_PROMPT=0, which wouldn't help.
func TestAgentWithoutTerminalIsNotBlamed(t *testing.T) {
	clearAgentMarkers(t)
	t.Setenv("FLY_NO_PROMPT", "")
	t.Setenv("CLAUDECODE", "1")

	ios, _, _, _ := iostreams.Test()
	setNeverPromptFromEnv(ios)

	assert.False(t, ios.IsInteractive())
	assert.Empty(t, promptsOffForAgent)

	errIOS, _, _, errOut := iostreams.Test()
	printError(errIOS, errIOS.ColorScheme(), nil, fmt.Errorf("wrapped: %w", prompt.ErrNonInteractive))

	assert.NotContains(t, errOut.String(), "FLY_NO_PROMPT=0")
	assert.NotContains(t, errOut.String(), "coding agent")
}

// An agent reads the advice and acts on it, so the way forward for an agent
// (a flag, --yes) comes before the opt-out meant for a person, and the generic
// "isn't running in a terminal" reason isn't printed alongside the real one.
func TestAgentAdviceOrder(t *testing.T) {
	clearAgentMarkers(t)
	t.Setenv("FLY_NO_PROMPT", "")
	t.Setenv("CODEX_SANDBOX", "seatbelt")

	setNeverPromptFromEnv(ttyStreams())

	for _, err := range []error{
		fmt.Errorf("wrapped: %w", prompt.ErrNonInteractive),
		errors.New("a machine ID must be specified when not running interactively"),
		errors.New("--watch is not supported for non-interactive sessions"),
	} {
		ios, _, _, errOut := iostreams.Test()
		printError(ios, ios.ColorScheme(), nil, err)
		out := strings.Join(strings.Fields(errOut.String()), " ")

		assert.Contains(t, out, "CODEX_SANDBOX is set", "%v", err)
		assert.NotContains(t, out, "isn't running in a terminal", "%v", err)
		assert.Less(t, strings.Index(out, "--yes"), strings.Index(out, "FLY_NO_PROMPT=0"), "%v:\n%s", err, out)
		assert.Equal(t, 1, strings.Count(out, "FLY_NO_PROMPT=0"), "one explanation, not two: %s", out)
	}
}

// fly status --watch and others that wait for a person refuse when an agent
// ran flyctl, even if it set FLY_NO_PROMPT=1 itself, but not when
// FLY_NO_PROMPT=0 says a person is answering.
func TestAgentRun(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{name: "no agent"},
		{name: "no agent, FLY_NO_PROMPT=1", env: map[string]string{"FLY_NO_PROMPT": "1"}},
		{name: "agent", env: map[string]string{"CLAUDECODE": "1"}, want: "CLAUDECODE"},
		{name: "agent, FLY_NO_PROMPT=1", env: map[string]string{"CLAUDECODE": "1", "FLY_NO_PROMPT": "1"}, want: "CLAUDECODE"},
		{name: "agent, FLY_NO_PROMPT=0", env: map[string]string{"CURSOR_AGENT": "1", "FLY_NO_PROMPT": "0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearAgentMarkers(t)
			t.Setenv("FLY_NO_PROMPT", "")

			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			ios := ttyStreams()
			ios.SetAgentRun("STALE")
			setNeverPromptFromEnv(ios)

			assert.Equal(t, tc.want, ios.AgentRun())
		})
	}
}

// An error that says what to do instead doesn't also get the generic agent
// advice to pass a flag or --yes.
func TestAgentNoteSkippedForErrorWithSuggestion(t *testing.T) {
	clearAgentMarkers(t)
	t.Setenv("FLY_NO_PROMPT", "")
	t.Setenv("CLAUDECODE", "1")

	setNeverPromptFromEnv(ttyStreams())

	ios, _, _, errOut := iostreams.Test()
	printError(ios, ios.ColorScheme(), nil, flyerr.WithSuggestion(
		errors.New("--watch is not supported for non-interactive sessions"),
		"Run fly status without --watch to see the status once."))

	assert.Contains(t, errOut.String(), "Run fly status without --watch")
	assert.NotContains(t, errOut.String(), "--yes")
}
