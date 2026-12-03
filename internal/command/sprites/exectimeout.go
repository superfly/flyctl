package sprites

import (
	"fmt"
	"time"

	sprites "github.com/superfly/sprites-go"

	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/iostreams"
)

// timeoutExitCode is the status 'fly sprites exec --timeout' exits with when
// the command ran out of time, as timeout(1) does.
const timeoutExitCode = 124

// timeoutKillGrace is how long a timed-out command gets to exit after TERM
// before it is sent KILL, and then how long it gets to exit after KILL. It is
// a variable so tests need not wait for it.
var timeoutKillGrace = 5 * time.Second

// timeoutOutcome is how a command stopped by --timeout ended.
type timeoutOutcome struct {
	// finished is set when the command exited before it could be stopped.
	finished bool
	// exited is set when the command exited, on its own or when stopped.
	exited bool
	// err is what waiting for the command returned.
	err error
}

// stopTimedOut stops a command that ran past --timeout: TERM, then KILL when
// it is still running timeoutKillGrace later. The exec WebSocket does not
// enforce a timeout itself, so the CLI does.
func stopTimedOut(io *iostreams.IOStreams, sprite *sprites.Sprite, cmd *sprites.Cmd, session *sessionInfo, waitDone <-chan error) timeoutOutcome {
	// The command may have finished just as the time ran out.
	select {
	case err := <-waitDone:
		return timeoutOutcome{finished: true, exited: true, err: err}
	default:
	}

	for _, name := range []string{"TERM", "KILL"} {
		if err := signalRemote(cmd, sprite, session, name); err != nil {
			fmt.Fprintf(io.ErrOut, "Could not send %s to the timed-out command: %v\n", name, err)
		}

		select {
		case err := <-waitDone:
			return timeoutOutcome{exited: true, err: err}
		case <-time.After(timeoutKillGrace):
		}
	}

	return timeoutOutcome{}
}

// timeoutResult is the result of a command stopped by --timeout. A command
// that finished before it could be stopped keeps its own result.
func timeoutResult(io *iostreams.IOStreams, timeout time.Duration, outcome timeoutOutcome) error {
	if outcome.finished {
		return remoteResult(outcome.err)
	}

	if outcome.exited {
		fmt.Fprintf(io.ErrOut, "Error: the command timed out after %s and was stopped\n", timeout)
	} else {
		fmt.Fprintf(io.ErrOut, "Error: the command timed out after %s; it did not exit when stopped and may still be running\n", timeout)
	}

	return &flyerr.ExitCodeError{Code: timeoutExitCode}
}
