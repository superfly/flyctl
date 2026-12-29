package cli

import (
	"strconv"

	clientsignals "github.com/superfly/client-signals/go"
	"github.com/superfly/flyctl/iostreams"
)

// runTags describe who ran flyctl and how, for every Sentry event of the
// run. They let us split errors by coding agent, CI and terminal, and see
// whether prompts were on, so we can tell whether a change helped agents.
//
// operator follows client-signals' precedence (ci > agent > interactive), so
// an agent running in CI is "ci"; agent is set either way. prompts_off_by is
// the marker from flyctl's own, stricter agent list (agentprompt.go) that
// turned prompts off, which may differ from client-signals' agent.
//
// The background agent (fly agent run) replaces these with its own tags,
// since it outlives the command that started it.
//
// runTagsFor reads the terminal and prompt state now, at the start of the
// run, because commands change the streams later (fly setup agent points Out
// at ErrOut while it logs in), and reading them from a capture on another
// goroutine would race with that. Only the client-signals detection, which
// looks up the parent process, is left for the returned function.
func runTagsFor(io *iostreams.IOStreams) func(clientsignals.Signals) map[string]string {
	prompts := "off"
	if io.IsInteractive() {
		prompts = "on"
	}
	terminal := strconv.FormatBool(io.IsStdinTTY() && io.IsStdoutTTY())
	promptsOffBy := promptsOffForAgent

	return func(s clientsignals.Signals) map[string]string {
		return map[string]string{
			"operator":       s.Operator(),
			"agent":          s.Agent,
			"ci":             strconv.FormatBool(s.CI),
			"terminal":       terminal,
			"prompts":        prompts,
			"prompts_off_by": promptsOffBy,
		}
	}
}
