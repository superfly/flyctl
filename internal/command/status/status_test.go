package status

import (
	"context"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"

	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/iostreams"
)

// --watch needs a person at a terminal, not prompts: FLY_NO_PROMPT=1 in a
// terminal lets it run, but no terminal or a coding agent doesn't.
func TestWatchNeedsPersonAtTerminal(t *testing.T) {
	const refused = "--watch is not supported for non-interactive sessions; run fly status without --watch"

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
			ios.SetPromptsOffForAgent(tc.agent)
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
