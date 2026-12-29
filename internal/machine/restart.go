package machine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/watch"
	"github.com/superfly/flyctl/iostreams"
)

// Restart restarts m and waits for it to start and, unless told not to, pass its health checks.
// A signal or timeout missing from input comes from the Machine's stop config, as in a deploy: the
// restart endpoint doesn't read that config and sends SIGINT.
func Restart(ctx context.Context, appName string, m *fly.Machine, input *fly.RestartMachineInput, nonce string) error {
	var (
		flapsClient = flapsutil.ClientFromContext(ctx)
		io          = iostreams.FromContext(ctx)
		colorize    = io.ColorScheme()
	)

	fmt.Fprintf(io.Out, "Restarting machine %s\n", colorize.Bold(m.ID))
	if err := flapsClient.Restart(ctx, appName, restartInput(m, *input), nonce); err != nil {
		if errors.Is(err, &flaps.FlapsError{ResponseStatusCode: http.StatusRequestTimeout}) {
			return fmt.Errorf("restart request timed out before flyctl could confirm the outcome: %w", err)
		}
		return fmt.Errorf("could not stop machine %s: %w", m.ID, err)
	}

	if err := WaitForStartOrStop(ctx, appName, &fly.Machine{ID: m.ID}, "start", time.Minute*5); err != nil {
		return err
	}

	if !input.SkipHealthChecks {
		if err := watch.MachinesChecks(ctx, appName, []*fly.Machine{m}); err != nil {
			return fmt.Errorf("failed to wait for health checks to pass: %w", err)
		}
	}
	fmt.Fprintf(io.Out, "Machine %s restarted successfully!\n", colorize.Bold(m.ID))

	return nil
}

// restartInput takes input by value because callers share one input between Machines.
func restartInput(m *fly.Machine, input fly.RestartMachineInput) fly.RestartMachineInput {
	input.ID = m.ID
	if m.Config == nil || m.Config.StopConfig == nil {
		return input
	}
	stop := m.Config.StopConfig
	if input.Signal == "" && stop.Signal != nil {
		input.Signal = *stop.Signal
	}
	if input.Timeout == 0 && stop.Timeout != nil {
		input.Timeout = stop.Timeout.Duration
	}

	return input
}
