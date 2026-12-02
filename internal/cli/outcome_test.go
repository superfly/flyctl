package cli

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/AlecAivazis/survey/v2/terminal"
	"github.com/stretchr/testify/require"
	tracecmd "github.com/superfly/flyctl/internal/command/trace"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/metrics"
)

func TestCommandOutcome(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want metrics.Outcome
	}{
		{"success", nil, metrics.OutcomeOK},
		{"remote command exited non-zero", &flyerr.ExitCodeError{Code: 2}, metrics.OutcomeRelayedExit},
		{"traced child exited non-zero", fmt.Errorf("trace: %w", &tracecmd.ExitError{Code: 1}), metrics.OutcomeRelayedExit},
		{"signal", fmt.Errorf("proxy: %w", context.Canceled), metrics.OutcomeInterrupted},
		{"ctrl-c at a prompt", terminal.InterruptErr, metrics.OutcomeInterrupted},
		{"deadline", context.DeadlineExceeded, metrics.OutcomeError},
		{"error", errors.New("could not find app"), metrics.OutcomeError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, commandOutcome(tc.err))
		})
	}
}
