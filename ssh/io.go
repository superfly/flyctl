package ssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/tracing"
	"golang.org/x/crypto/ssh"
	"golang.org/x/term"
)

const (
	DefaultHeight = 40
	DefaultWidth  = 80
)

var modes = ssh.TerminalModes{
	ssh.ECHO:          0,     // disable echoing
	ssh.TTY_OP_ISPEED: 14400, // input speed = 14.4kbaud
	ssh.TTY_OP_OSPEED: 14400, // output speed = 14.4kbaud
}

// FdReader is an io.Reader with an Fd function
type FdReader interface {
	io.Reader
	Fd() uintptr
}

type SessionIO struct {
	Stdin  io.Reader
	Stdout io.WriteCloser
	Stderr io.WriteCloser

	AllocPTY  bool
	TermEnv   string
	OnStarted func()
}

func getFd(reader io.Reader) (fd int, ok bool) {
	fdthing, ok := reader.(FdReader)
	if !ok {
		return 0, false
	}

	fd = int(fdthing.Fd())

	return fd, term.IsTerminal(fd)
}

func (s *SessionIO) attach(ctx context.Context, sess *ssh.Session, cmd string) error {

	if s.AllocPTY {
		width, height := DefaultWidth, DefaultHeight

		if fd, ok := getFd(s.Stdin); ok {
			state, err := term.MakeRaw(fd)
			if err != nil {
				return tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorSSHLocalTerminal)
			}
			defer term.Restore(fd, state)
		}

		if w, h, err := s.getAndWatchSize(ctx, sess); err == nil {
			width, height = w, h
		}

		_, finishPTY := tracing.StartSSHPhase(ctx, "pty")
		if err := sess.RequestPty(s.TermEnv, height, width, modes); err != nil {
			err = tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorSSHPTYRequest)
			finishPTY(err)
			return err
		}
		finishPTY(nil)
	}

	stdin, err := sess.StdinPipe()
	if err != nil {
		return tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorSSHSessionIO)
	}

	stdout, err := sess.StdoutPipe()
	if err != nil {
		return tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorSSHSessionIO)
	}

	stderr, err := sess.StderrPipe()
	if err != nil {
		return tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorSSHSessionIO)
	}

	return s.attachPipes(ctx, stdin, stdout, stderr, func() error {
		if cmd == "" {
			_, finishRequest := tracing.StartSSHPhase(ctx, "shell_request")
			err := sess.Shell()
			finishRequest(tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorSSHShellStart))
			if err == nil && s.OnStarted != nil {
				s.OnStarted()
			}

			// attachPipes treats a bare EOF as a normal disconnect.
			if err == io.EOF {
				return err
			}

			return tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorSSHShellStart)
		}

		_, finishRequest := tracing.StartSSHPhase(ctx, "exec_request")
		err := sess.Start(cmd)
		finishRequest(tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorSSHExecStart))
		if err != nil {
			if err == io.EOF {
				return err
			}
			return tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorSSHExecStart)
		}
		if s.OnStarted != nil {
			s.OnStarted()
		}

		return sess.Wait()
	})
}

// ErrExecRejected is returned when the server refuses to run a command.
var ErrExecRejected = errors.New("the server rejected the command")

func (s *SessionIO) attachPipes(ctx context.Context, stdin io.WriteCloser, stdout, stderr io.Reader, run func() error) error {
	var closeStdin sync.Once
	defer closeStdin.Do(func() {
		stdin.Close()
	})

	go func() {
		defer closeStdin.Do(func() {
			stdin.Close()
		})
		if s.Stdin != nil {
			io.Copy(stdin, s.Stdin)
		}
	}()
	var outputCopies sync.WaitGroup
	copyOutput := func(dst io.Writer, src io.Reader) {
		defer outputCopies.Done()
		_, _ = io.Copy(dst, src)
	}
	if s.Stdout != nil {
		outputCopies.Add(1)
		go copyOutput(s.Stdout, stdout)
	}

	if s.Stderr != nil {
		outputCopies.Add(1)
		go copyOutput(s.Stderr, stderr)
	}

	cmdC := make(chan error, 1)
	go func() {
		err := run()
		if err == io.EOF {
			err = nil
		}
		// x/crypto/ssh reports a refused exec request as "ssh: command <cmd>
		// failed", which would carry the user's command line into Sentry.
		if err != nil && strings.HasPrefix(err.Error(), "ssh: command ") && strings.HasSuffix(err.Error(), " failed") {
			err = tracing.WithWorkflowErrorCode(ErrExecRejected, tracing.WorkflowErrorSSHExecStart)
		}
		cmdC <- err
	}()

	select {
	case err := <-cmdC:
		// The remote command may finish before the output-copy goroutines are
		// scheduled. Drain both pipes before returning so short-lived commands do
		// not lose their final output.
		outputCopies.Wait()

		return err
	case <-ctx.Done():
		// Include the cause (e.g. "interrupt signal received") as text, not
		// %w: wrapping it would make the CLI treat this as a silent
		// cancellation and hide the warning that the process may still run.
		cause := context.Cause(ctx)
		err := fmt.Errorf("session forcibly closed; the remote process may still be running (%v)", cause)
		// The user closing the session is not a bug; a deadline is.
		if errors.Is(cause, context.Canceled) {
			err = flyerr.Expected(err)
		}

		return tracing.WithWorkflowErrorCode(err, tracing.WorkflowErrorCodeFor(ctx.Err()))
	}
}
