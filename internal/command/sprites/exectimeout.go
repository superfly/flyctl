package sprites

import (
	"fmt"
	"strings"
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
	// lost is set when the connection dropped before the command was seen
	// to exit, so whether it did is not known.
	lost bool
	// sent is the signals that were sent.
	sent []string
	// gone is set when, with no connection, the session was found to have
	// ended before any signal reached it: its result is not known.
	gone bool
	// err is what waiting for the command returned.
	err error
}

// stopTimedOut stops a command that ran past --timeout: TERM, then KILL when
// it is still running timeoutKillGrace later. The exec WebSocket does not
// enforce a timeout itself, so the CLI does.
//
// A nil waitDone means there is no connection to see the command exit on:
// the signals are sent by session ID and the outcome is not known. A
// connection that drops while the command is being stopped is the same.
func stopTimedOut(io *iostreams.IOStreams, sprite *sprites.Sprite, cmd *sprites.Cmd, session *sessionInfo, waitDone <-chan error) timeoutOutcome {
	lost := waitDone == nil

	// The command may have finished just as the time ran out.
	select {
	case err := <-waitDone:
		if !isConnectionDrop(err) {
			return timeoutOutcome{finished: true, exited: true, err: err}
		}

		lost, waitDone = true, nil
	default:
	}

	var sent []string

	// With no connection to see it exit on, the sprite no longer listing the
	// session is how to tell it ended: stopped by a signal sent, or on its
	// own before any was.
	ended := func() (timeoutOutcome, bool) {
		if !lost || !sessionGone(sprite, session) {
			return timeoutOutcome{}, false
		}

		if len(sent) == 0 {
			return timeoutOutcome{gone: true}, true
		}

		return timeoutOutcome{exited: true, sent: sent}, true
	}

	for _, name := range []string{"TERM", "KILL"} {
		if outcome, ok := ended(); ok {
			return outcome
		}

		if err := signalRemote(cmd, sprite, session, name); err != nil {
			fmt.Fprintf(io.ErrOut, "Could not send %s to the timed-out command: %v\n", name, err)
		} else {
			sent = append(sent, name)
		}

		grace := time.NewTimer(timeoutKillGrace)

		select {
		case err := <-waitDone:
			if !isConnectionDrop(err) {
				grace.Stop()
				return timeoutOutcome{exited: true, err: err, sent: sent}
			}

			// A drop is not the command exiting: give it the rest of its
			// grace, and send KILL by session ID.
			lost, waitDone = true, nil
			<-grace.C
		case <-grace.C:
		}
	}

	if outcome, ok := ended(); ok {
		return outcome
	}

	return timeoutOutcome{lost: lost, sent: sent}
}

// sessionGone reports whether the sprite no longer lists the session.
func sessionGone(sprite *sprites.Sprite, session *sessionInfo) bool {
	id := session.get()

	return id != "" && sessionEnded(sprite, id)
}

// timeoutResult is the result of a command stopped by --timeout. A command
// that finished before it could be stopped keeps its own result.
func timeoutResult(io *iostreams.IOStreams, timeout time.Duration, outcome timeoutOutcome) error {
	if outcome.finished {
		return remoteResult(outcome.err)
	}

	switch {
	case outcome.gone:
		fmt.Fprintf(io.ErrOut, "Error: the command reached the %s timeout while the connection was down, and its session had already ended, so its exit status is not known\n", timeout)
	case outcome.exited:
		fmt.Fprintf(io.ErrOut, "Error: the command timed out after %s and was stopped\n", timeout)
	case outcome.lost && len(outcome.sent) == 0:
		fmt.Fprintf(io.ErrOut, "Error: the command timed out after %s and could not be stopped while the connection was down; it may still be running\n", timeout)
	case outcome.lost:
		fmt.Fprintf(io.ErrOut, "Error: the command timed out after %s and was sent %s, but the connection was down, so whether it stopped is not known\n",
			timeout, strings.Join(outcome.sent, " and "))
	default:
		fmt.Fprintf(io.ErrOut, "Error: the command timed out after %s; it did not exit when stopped and may still be running\n", timeout)
	}

	return &flyerr.ExitCodeError{Code: timeoutExitCode}
}
