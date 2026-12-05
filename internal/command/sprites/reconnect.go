package sprites

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	sprites "github.com/superfly/sprites-go"

	"github.com/superfly/flyctl/internal/flyerr"
)

// A session whose connection drops after it started is reattached by its ID,
// asking for its output from the last byte received, so nothing is shown
// twice or skipped. These bound how long that is tried for. They are
// variables so tests need not wait for them.
var (
	reconnectInitialDelay = 500 * time.Millisecond
	reconnectMaxDelay     = 8 * time.Second
	reconnectWindow       = 60 * time.Second
)

// outputCursor counts the output payload bytes a session has delivered. A
// sprite numbers a session's output the same way, stdout and stderr together,
// so the count is the offset to reattach from.
type outputCursor struct {
	n atomic.Int64
}

func (c *outputCursor) offset() int64 { return c.n.Load() }

// writer counts what is written through it to w.
func (c *outputCursor) writer(w io.Writer) io.Writer {
	return &countingWriter{cursor: c, w: w}
}

type countingWriter struct {
	cursor *outputCursor
	w      io.Writer
}

func (cw *countingWriter) Write(p []byte) (int, error) {
	// Count what the sprite delivered, written in full or not: a reattach
	// must not ask for it again.
	cw.cursor.n.Add(int64(len(p)))

	return cw.w.Write(p)
}

// remoteInput hands a session's input to one connection at a time. The SDK
// reads stdin in a goroutine of its own that, once its connection drops, is
// left blocked on the next read and then throws away what it reads. So input
// is read here, once, and each connection gets a reader that stops when the
// connection does, leaving the rest for the next one.
type remoteInput struct {
	src io.Reader

	once sync.Once
	data chan []byte
}

func newRemoteInput(src io.Reader) *remoteInput {
	return &remoteInput{src: src, data: make(chan []byte)}
}

func (in *remoteInput) pump() {
	defer close(in.data)

	for {
		buf := make([]byte, 32*1024)

		n, err := in.src.Read(buf)
		if n > 0 {
			in.data <- buf[:n]
		}

		if err != nil {
			return
		}
	}
}

// conn returns the input for one connection, and a function to call when
// that connection is over.
func (in *remoteInput) conn() (io.Reader, func()) {
	in.once.Do(func() { go in.pump() })

	r := &connInput{in: in, done: make(chan struct{})}

	var once sync.Once

	return r, func() { once.Do(func() { close(r.done) }) }
}

type connInput struct {
	in      *remoteInput
	done    chan struct{}
	pending []byte
}

func (r *connInput) Read(p []byte) (int, error) {
	if len(r.pending) == 0 {
		select {
		case <-r.done:
			return 0, io.EOF
		case data, ok := <-r.in.data:
			if !ok {
				return 0, io.EOF
			}

			r.pending = data
		}
	}

	n := copy(p, r.pending)
	r.pending = r.pending[n:]

	return n, nil
}

// teeWriter writes to a and then to w. It is for callers where the io
// package is shadowed.
func teeWriter(a, w io.Writer) io.Writer {
	return io.MultiWriter(a, w)
}

// isConnectionDrop reports whether err, from waiting on a session or starting
// a reattach, means the connection was lost rather than that the session
// ended or was refused. A sprite closes with 1012 or 1013 when it or the
// API is restarting, as for a deploy or a checkpoint.
func isConnectionDrop(err error) bool {
	if err == nil {
		return false
	}

	var exitErr *sprites.ExitError
	if errors.As(err, &exitErr) {
		return false
	}

	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}

	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) {
		switch closeErr.Code {
		case websocket.CloseNormalClosure, // without the session's exit status
			websocket.CloseGoingAway,
			websocket.CloseAbnormalClosure,
			websocket.CloseServiceRestart,
			websocket.CloseTryAgainLater,
			1014: // bad gateway
			return true
		default:
			return false
		}
	}

	var apiErr *sprites.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode != 0 {
		return apiErr.StatusCode >= 500
	}

	if m := httpStatusRegex.FindStringSubmatch(err.Error()); m != nil {
		status, _ := strconv.Atoi(m[1])
		return status >= 500
	}

	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNABORTED) {
		return true
	}

	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}

	msg := strings.ToLower(err.Error())
	for _, sign := range []string{
		"connection closed", "connection reset", "connection refused", "connection aborted",
		"broken pipe", "unexpected eof", "i/o timeout", "no such host", "network is unreachable",
	} {
		if strings.Contains(msg, sign) {
			return true
		}
	}

	return false
}

// isAttachRefused reports whether a reattach was turned down once connected,
// as a sprite does when it no longer holds the output from the offset asked
// for, or no longer has the session.
func isAttachRefused(err error) bool {
	var closeErr *websocket.CloseError
	return errors.As(err, &closeErr) && closeErr.Code == websocket.CloseInternalServerErr
}

// connection is one WebSocket of a session.
type connection struct {
	cmd *sprites.Cmd

	// release ends the connection's input and context once it is over.
	release func()

	// attached is closed when the sprite confirms the session, with its
	// session_info message.
	attached <-chan struct{}

	waitDone chan error
}

// wait starts waiting for the connection to end.
func (c *connection) wait() {
	c.waitDone = make(chan error, 1)
	go func() { c.waitDone <- c.cmd.Wait() }()
}

// reattachOutcome is how a reattach ended.
type reattachOutcome int

const (
	reattached reattachOutcome = iota
	reattachDetached
	reattachInterrupted
	reattachFailed
	// reattachTimedOut is --timeout running out while reattaching.
	reattachTimedOut
)

// reattacher reattaches to a session whose connection dropped.
type reattacher struct {
	id string

	// connect opens a connection that attaches to the session, from offset
	// when it is not nil, and shows notice once the sprite confirms it,
	// before any of its output. It does not start it.
	connect func(offset *int64, notice string) *connection

	// offset is where the output received so far ends, when it is known.
	// It is not known for a TTY session attached to without one, whose
	// sprite replays its recent screen instead.
	offset      func() int64
	offsetKnown bool

	// notify tells the user what is happening.
	notify func(msg string)

	detached  <-chan struct{}
	quit      <-chan os.Signal
	interrupt <-chan struct{}
	// timedOut fires when --timeout runs out; nil without one.
	timedOut <-chan time.Time

	// gapSkipped is set when run reattached without an offset, after the
	// sprite refused the one asked for. The output count no longer matches
	// the sprite's from then on, so later reattaches can't use it.
	gapSkipped bool

	// afterGap is set when an earlier reattach skipped a gap, so this one
	// goes without an offset and output may be missed or repeated.
	afterGap bool
}

// run tries to reattach until it succeeds, the session is gone, the window
// passes, or the user stops it. cause is why the connection dropped.
func (r *reattacher) run(cause error) (*connection, reattachOutcome, error) {
	var (
		deadline   = time.Now().Add(reconnectWindow)
		delay      = reconnectInitialDelay
		useOffset  = r.offsetKnown
		notified   bool
		skippedGap bool
	)

	for {
		var offset *int64
		if useOffset {
			o := r.offset()
			offset = &o
		}

		conn := r.connect(offset, reattachNotice(r.id, notified, skippedGap, r.afterGap))

		startDone := make(chan error, 1)
		go func() { startDone <- conn.cmd.Start() }()

		var err error

		select {
		case err = <-startDone:
		case <-r.detached:
			conn.release()
			return nil, reattachDetached, nil
		case <-r.quit:
			conn.release()
			return nil, reattachDetached, nil
		case <-r.interrupt:
			conn.release()
			return nil, reattachInterrupted, nil
		case <-r.timedOut:
			conn.release()
			return nil, reattachTimedOut, nil
		}

		if err == nil {
			conn.wait()

			select {
			case <-conn.attached:
				r.gapSkipped = skippedGap
				return conn, reattached, nil
			case err = <-conn.waitDone:
				// The sprite may have confirmed the session and then sent
				// its exit status, all before this looked.
				select {
				case <-conn.attached:
					conn.waitDone <- err
					r.gapSkipped = skippedGap
					return conn, reattached, nil
				default:
				}
			case <-r.detached:
				conn.release()
				return nil, reattachDetached, nil
			case <-r.quit:
				conn.release()
				return nil, reattachDetached, nil
			case <-r.interrupt:
				conn.release()
				return nil, reattachInterrupted, nil
			case <-r.timedOut:
				conn.release()
				return nil, reattachTimedOut, nil
			}
		}

		conn.release()

		// The sprite keeps a bounded amount of output. If what was missed no
		// longer fits, carry on from what it still has.
		if useOffset && !skippedGap && isAttachRefused(err) {
			useOffset = false
			skippedGap = true

			continue
		}

		if !isConnectionDrop(err) && !isTransient(err) {
			return nil, reattachFailed, fmt.Errorf("could not reattach to session %s: %w", r.id, err)
		}

		if time.Now().Add(delay).After(deadline) {
			return nil, reattachFailed, fmt.Errorf("could not reconnect to session %s within %s: %w", r.id, reconnectWindow, err)
		}

		if !notified {
			notified = true
			r.notify(fmt.Sprintf("Connection to session %s lost (%v). Reconnecting...", r.id, cause))
		}

		select {
		case <-time.After(delay):
		case <-r.detached:
			return nil, reattachDetached, nil
		case <-r.quit:
			return nil, reattachDetached, nil
		case <-r.interrupt:
			return nil, reattachInterrupted, nil
		case <-r.timedOut:
			return nil, reattachTimedOut, nil
		}

		delay = min(delay*2, reconnectMaxDelay)
	}
}

// mayHaveEnded reports whether a failed reattach could mean the session
// ended while the connection was down: the sprite refused it, or no longer
// knows it.
func mayHaveEnded(err error) bool {
	if isAttachRefused(err) {
		return true
	}

	var apiErr *sprites.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode != 0 {
		return apiErr.StatusCode == 404
	}

	m := httpStatusRegex.FindStringSubmatch(err.Error())

	return m != nil && m[1] == "404"
}

// sessionEnded reports whether the sprite no longer lists session id, as it
// does once the session's command has exited. It is false when that can't be
// told.
func sessionEnded(sprite *sprites.Sprite, id string) bool {
	return sessionEndedWithin(sprite, id, 10*time.Second)
}

// sessionEndedWithin is sessionEnded, giving up on the sprite after wait.
func sessionEndedWithin(sprite *sprites.Sprite, id string, wait time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()

	list, err := sprite.ListSessions(ctx)
	if err != nil {
		return false
	}

	for _, s := range list {
		if s.ID == id {
			return false
		}
	}

	return true
}

// sessionEndedError explains a session that ended while the connection to it
// was down, so that its exit status was never received.
func sessionEndedError(id string, cause error) error {
	return flyerr.WithSuggestion(
		fmt.Errorf("connection to session %s lost (%w), and the session ended before it could be reattached, so its exit status is not known", id, cause),
		"Check the command's output or its own logs for whether it succeeded.",
	)
}

// reattachNotice is what to say once a reattach succeeds.
func reattachNotice(id string, notified, skippedGap, afterGap bool) string {
	switch {
	case skippedGap:
		return fmt.Sprintf("Reconnected to session %s. Output from while the connection was down that the sprite no longer kept is missing.", id)
	case afterGap:
		return fmt.Sprintf("Reconnected to session %s. Output from while the connection was down may be missing or repeated.", id)
	case notified:
		return fmt.Sprintf("Reconnected to session %s.", id)
	default:
		return ""
	}
}

// reattachSuggestion is how to get back to a session this run lost.
func reattachSuggestion(sprite *sprites.Sprite, id string) string {
	return fmt.Sprintf("The command may still be running. Reattach with 'fly sprites sessions attach -s %s %s'.", sprite.Name(), id)
}

// stdinForwardedError explains why a session whose input was being forwarded
// from a pipe or file is not reattached to.
func stdinForwardedError(sprite *sprites.Sprite, id string, cause error) error {
	return flyerr.WithSuggestion(
		fmt.Errorf("connection to session %s lost (%w); not reconnecting, since stdin was being forwarded and input sent around the drop may have been lost", id, cause),
		reattachSuggestion(sprite, id),
	)
}
