package cli

import (
	"os"
	"strings"

	"github.com/superfly/flyctl/iostreams"
)

// agentPromptMarker is an environment variable that a coding agent sets on
// the commands it runs. An empty value matches any non-empty value.
type agentPromptMarker struct {
	env   string
	value string
}

// agentPromptMarkers turn prompts off when FLY_NO_PROMPT isn't set. Some
// agent harnesses run commands under a pseudo-terminal, so flyctl would
// otherwise show a prompt nobody answers and hang until the agent gives up.
//
// This is a stricter list than client-signals' agent markers, which only label
// telemetry. It keeps only variables an agent sets on its own tool
// subprocesses, never ones also found in a person's terminal: CURSOR_TRACE_ID
// is set in Cursor's integrated terminal, REPL_ID in every Replit shell,
// TERM_PROGRAM=kiro in Kiro's, and AGENT, COPILOT_* and KILO_PLATFORM are
// settings people put in their profiles. See client-signals docs/markers.md
// for where each variable comes from.
var agentPromptMarkers = []agentPromptMarker{
	{env: "FLY_INVOKED_BY"},
	{env: "CLAUDECODE", value: "1"},
	{env: "CLAUDE_CODE_ENTRYPOINT"},
	{env: "CURSOR_AGENT"},
	{env: "CODEX_SANDBOX"},
	{env: "CODEX_THREAD_ID"},
	{env: "GEMINI_CLI"},
	{env: "ANTIGRAVITY_AGENT"},
	{env: "AUGMENT_AGENT"},
	{env: "OPENCODE"},
	{env: "GOOSE_TERMINAL", value: "1"},
	{env: "PI_CODING_AGENT", value: "true"},
	{env: "OPENCLAW_CLI", value: "1"},
	{env: "OPENCLAW_SHELL", value: "exec"},
	{env: "GROK_AGENT", value: "1"},
}

// detectedAgentMarker returns the first agent marker set in the environment,
// or "" if there is none.
func detectedAgentMarker() string {
	for _, m := range agentPromptMarkers {
		v := os.Getenv(m.env)
		if v == "" {
			continue
		}

		if m.value == "" || v == m.value {
			return m.env
		}
	}

	return ""
}

// promptsOffForAgent names the agent marker that turned prompts off for this
// run, or is "" when it didn't: no marker, FLY_NO_PROMPT decided, or there was
// no terminal, so prompts were off anyway.
var promptsOffForAgent string

// setNeverPromptFromEnv turns prompts off when FLY_NO_PROMPT is truthy, or
// when it's unset and a coding agent ran flyctl. FLY_NO_PROMPT=0 (or false,
// no, off) keeps prompts on for an agent run, for harnesses that do relay
// prompts to a person.
//
// Like FLY_NO_PROMPT=1, this makes IOStreams.IsInteractive false, so output
// also takes its non-terminal form: progress as plain lines instead of
// spinners and redrawn lines, which reads better in an agent's transcript.
func setNeverPromptFromEnv(io *iostreams.IOStreams) {
	promptsOffForAgent = ""
	io.SetAgentRun("")

	noPrompt := strings.ToLower(os.Getenv("FLY_NO_PROMPT"))
	switch noPrompt {
	case "0", "f", "false", "n", "no", "off":
		return
	}

	// Recorded even when FLY_NO_PROMPT=1 decided prompts: an agent that sets
	// it still can't wait for something only a person ends.
	marker := detectedAgentMarker()
	io.SetAgentRun(marker)

	switch noPrompt {
	case "1", "ok", "t", "true", "y", "yes", "on":
		io.SetNeverPrompt(true)

		return
	}

	if marker == "" {
		return
	}

	if io.IsInteractive() {
		promptsOffForAgent = marker
	}

	io.SetNeverPrompt(true)
}

// promptsOffReason says why a prompt couldn't be shown.
func promptsOffReason() string {
	if promptsOffForAgent != "" {
		return "prompts are off because " + promptsOffForAgent + " is set, which means a coding agent ran this command"
	}

	return "it isn't running in a terminal or FLY_NO_PROMPT is set"
}

// agentPromptOptOut is for the person, or the harness relaying prompts to
// one, that flyctl mistook for an agent. It comes last: an agent that sets
// FLY_NO_PROMPT=0 brings back the prompt nobody answers.
func agentPromptOptOut() string {
	if promptsOffForAgent == "" {
		return ""
	}

	return "If a person is answering prompts in this session, set FLY_NO_PROMPT=0."
}

// agentPromptNote explains an error from a command that needed a terminal,
// when it's the agent marker that took the terminal away.
func agentPromptNote() string {
	if promptsOffForAgent == "" {
		return ""
	}

	return "This command needed a terminal, but " + promptsOffReason() + ". " +
		"Pass the value as a flag or argument instead, or --yes to confirm. " + agentPromptOptOut()
}
