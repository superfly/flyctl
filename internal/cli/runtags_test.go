package cli

import (
	"testing"

	"github.com/stretchr/testify/require"
	clientsignals "github.com/superfly/client-signals/go"
	"github.com/superfly/flyctl/iostreams"
)

func TestRunTags(t *testing.T) {
	t.Run("agent turned prompts off", func(t *testing.T) {
		clearAgentMarkers(t)
		t.Setenv("FLY_NO_PROMPT", "")
		t.Setenv("CLAUDECODE", "1")
		ios := ttyStreams()
		setNeverPromptFromEnv(ios)

		tags := runTagsFor(ios)(clientsignals.Signals{Agent: "claude-code", Interactive: true})
		require.Equal(t, map[string]string{
			"operator":       "agent",
			"agent":          "claude-code",
			"ci":             "false",
			"terminal":       "true",
			"prompts":        "off",
			"prompts_off_by": "CLAUDECODE",
		}, tags)
	})

	t.Run("person at a terminal", func(t *testing.T) {
		clearAgentMarkers(t)
		t.Setenv("FLY_NO_PROMPT", "")
		ios := ttyStreams()
		setNeverPromptFromEnv(ios)

		tags := runTagsFor(ios)(clientsignals.Signals{Interactive: true})
		require.Equal(t, "interactive", tags["operator"])
		require.Equal(t, "on", tags["prompts"])
		require.Equal(t, "true", tags["terminal"])
		require.Empty(t, tags["agent"])
		require.Empty(t, tags["prompts_off_by"])
	})

	t.Run("agent in CI without a terminal", func(t *testing.T) {
		clearAgentMarkers(t)
		t.Setenv("FLY_NO_PROMPT", "")
		t.Setenv("CLAUDECODE", "1")
		ios, _, _, _ := iostreams.Test()
		setNeverPromptFromEnv(ios)

		tags := runTagsFor(ios)(clientsignals.Signals{Agent: "claude-code", CI: true})
		require.Equal(t, "ci", tags["operator"])
		require.Equal(t, "claude-code", tags["agent"])
		require.Equal(t, "true", tags["ci"])
		require.Equal(t, "false", tags["terminal"])
		require.Equal(t, "off", tags["prompts"])
		// Prompts were off for want of a terminal, not because of the agent.
		require.Empty(t, tags["prompts_off_by"])
	})
}

// The terminal and prompt tags describe the streams at the start of the run,
// even if a command changes them before the first event is sent.
func TestRunTagsReadStreamsAtStart(t *testing.T) {
	clearAgentMarkers(t)
	t.Setenv("FLY_NO_PROMPT", "")
	ios, _, _, _ := iostreams.Test()
	setNeverPromptFromEnv(ios)

	tagsFor := runTagsFor(ios)
	ios.SetStdinTTY(true)
	ios.SetStdoutTTY(true)

	tags := tagsFor(clientsignals.Signals{})
	require.Equal(t, "false", tags["terminal"])
	require.Equal(t, "off", tags["prompts"])
}
