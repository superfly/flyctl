package status

import (
	"context"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"

	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/iostreams"
)

// --watch needs a person at a terminal, not prompts: FLY_NO_PROMPT=1 in a
// terminal lets it run, but no terminal or a coding agent doesn't.
func TestWatchNeedsPersonAtTerminal(t *testing.T) {
	const refused = "--watch is not supported for non-interactive sessions"

	for _, tc := range []struct {
		name        string
		stdinTTY    bool
		stdoutTTY   bool
		neverPrompt bool
		agent       string
		wantErr     string
	}{
		{name: "no terminal", wantErr: refused},
		{name: "stdin redirected", stdoutTTY: true, wantErr: refused},
		{name: "stdout piped", stdinTTY: true, wantErr: refused},
		{name: "coding agent with a terminal", stdinTTY: true, stdoutTTY: true, neverPrompt: true, agent: "CURSOR_AGENT", wantErr: refused},
		{name: "terminal", stdinTTY: true, stdoutTTY: true, wantErr: "--rate must be"},
		{name: "terminal, FLY_NO_PROMPT=1", stdinTTY: true, stdoutTTY: true, neverPrompt: true, wantErr: "--rate must be"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ios, _, _, _ := iostreams.Test()
			ios.SetStdinTTY(tc.stdinTTY)
			ios.SetStdoutTTY(tc.stdoutTTY)
			ios.SetNeverPrompt(tc.neverPrompt)
			ios.SetAgentRun(tc.agent)
			ctx := iostreams.NewContext(context.Background(), ios)

			// An invalid --rate stops runWatch right after the terminal
			// check, before it calls the API.
			flagSet := pflag.NewFlagSet("test", pflag.ContinueOnError)
			flagSet.Int("rate", 0, "")
			ctx = flagctx.NewContext(ctx, flagSet)

			assert.ErrorContains(t, runWatch(ctx), tc.wantErr)
		})
	}
}

func TestWatchRefusalSuggestsPlainStatus(t *testing.T) {
	ios, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), ios)

	err := runWatch(ctx)
	assert.EqualError(t, err, "--watch is not supported for non-interactive sessions")
	assert.Equal(t, "Run fly status without --watch to see the status once.", flyerr.GetErrorSuggestion(err))
}

// With a terminal, the refusal says which agent marker caused it and how a
// person gets --watch back; without one, the missing terminal is reason enough.
func TestWatchRefusalNamesAgentMarker(t *testing.T) {
	ios, _, _, _ := iostreams.Test()
	ios.SetStdinTTY(true)
	ios.SetStdoutTTY(true)
	ios.SetAgentRun("CLAUDECODE")

	err := runWatch(iostreams.NewContext(context.Background(), ios))
	assert.EqualError(t, err, "--watch is not supported for non-interactive sessions")

	suggestion := flyerr.GetErrorSuggestion(err)
	assert.Contains(t, suggestion, "CLAUDECODE is set")
	assert.Contains(t, suggestion, "Run fly status without --watch")
	assert.Contains(t, suggestion, "FLY_NO_PROMPT=0")

	ios.SetStdoutTTY(false)
	err = runWatch(iostreams.NewContext(context.Background(), ios))
	assert.Equal(t, "Run fly status without --watch to see the status once.", flyerr.GetErrorSuggestion(err))
}
