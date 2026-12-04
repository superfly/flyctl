package sprites

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sprites "github.com/superfly/sprites-go"
)

func TestRemoteExitCodeStaysInRange(t *testing.T) {
	for code, want := range map[int]int{0: 0, 7: 7, 255: 255, -1: 255, 256: 255} {
		assert.Equal(t, want, remoteExitCode(&sprites.ExitError{Code: code}), "code %d", code)
	}
}

func runToExitError(t *testing.T, name string, args ...string) *exec.ExitError {
	t.Helper()

	var exitErr *exec.ExitError
	require.True(t, errors.As(exec.Command(name, args...).Run(), &exitErr))

	return exitErr
}

func TestLocalExitCode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell and signals")
	}

	ctx := context.Background()

	// An ordinary failure keeps its status.
	assert.Equal(t, 3, localExitCode(ctx, runToExitError(t, "sh", "-c", "exit 3")))

	// Killed by a signal: 128 plus the signal, as a shell reports it.
	assert.Equal(t, 128+15, localExitCode(ctx, runToExitError(t, "sh", "-c", "kill -TERM $$")))

	// Killed because the command was interrupted: the interrupt status.
	cancelled, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(cancelled, "sleep", "10")
	require.NoError(t, cmd.Start())
	cancel()

	var exitErr *exec.ExitError
	require.True(t, errors.As(cmd.Wait(), &exitErr))
	assert.Equal(t, interruptedExitCode, localExitCode(cancelled, exitErr))
}
