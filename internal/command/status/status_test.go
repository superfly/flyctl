package status

import (
	"context"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"

	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/iostreams"
)

// --watch needs a terminal to redraw, not prompts: with prompts off but a
// terminal (FLY_NO_PROMPT=1, or a coding agent's pseudo-terminal) it runs.
func TestWatchNeedsTerminalNotPrompts(t *testing.T) {
	for _, tc := range []struct {
		name        string
		tty         bool
		neverPrompt bool
		wantErr     string
	}{
		{name: "no terminal", wantErr: "--watch is not supported for non-interactive sessions"},
		{name: "terminal", tty: true, wantErr: "--rate must be"},
		{name: "terminal, prompts off", tty: true, neverPrompt: true, wantErr: "--rate must be"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ios, _, _, _ := iostreams.Test()
			ios.SetStdoutTTY(tc.tty)
			ios.SetStdinTTY(tc.tty)
			ios.SetNeverPrompt(tc.neverPrompt)
			ctx := iostreams.NewContext(context.Background(), ios)

			// An invalid --rate stops runWatch right after the terminal
			// check, before it calls the API.
			flagSet := pflag.NewFlagSet("test", pflag.ContinueOnError)
			flagSet.Int("rate", 0, "")
			ctx = flagctx.NewContext(ctx, flagSet)

			err := runWatch(ctx)
			assert.ErrorContains(t, err, tc.wantErr)
		})
	}
}
