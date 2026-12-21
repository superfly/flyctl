package ssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"github.com/superfly/flyctl/internal/tracing"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/crypto/ssh"
)

type Client struct {
	Addr string
	User string

	Dial func(ctx context.Context, network, addr string) (net.Conn, error)

	PrivateKey, Certificate string

	Client    *ssh.Client
	conn      ssh.Conn
	attemptID string
}

func (c *Client) Close() error {
	if c.conn != nil {
		if err := c.conn.Close(); err != nil {
			return err
		}
	}

	c.conn = nil

	return nil
}

func (c *Client) Connect(ctx context.Context) (err error) {
	return c.connect(ctx, true)
}

func (c *Client) connect(ctx context.Context, retryEOF bool) (err error) {
	ctx, c.attemptID = tracing.NewSSHAttempt(ctx)
	_, finishCredentials := tracing.StartSSHPhase(ctx, "credentials")
	defer func() { finishCredentials(err) }()
	pubKey, _, _, _, err := ssh.ParseAuthorizedKey([]byte(c.Certificate))
	if err != nil {
		return tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorSSHCredentials)
	}

	cert, ok := pubKey.(*ssh.Certificate)
	if !ok {
		return tracing.WithWorkflowErrorCode(errors.New("SSH public key must be a certificate"), tracing.WorkflowErrorSSHCredentials)
	}
	ctx = tracing.WithSSHCertificate(ctx, cert, time.Now())

	keySigner, err := ssh.ParsePrivateKey([]byte(c.PrivateKey))
	if err != nil {
		return tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorSSHCredentials)
	}

	signer, err := ssh.NewCertSigner(cert, keySigner)
	if err != nil {
		return tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorSSHCredentials)
	}
	finishCredentials(nil)

	dialCtx, finishDial := tracing.StartSSHPhase(ctx, "dial")
	tcpConn, err := c.Dial(dialCtx, "tcp", c.Addr)
	if err != nil {
		err = tracing.WithWorkflowErrorFallback(fmt.Errorf("dial: %w", err), tracing.WorkflowErrorSSHDial)
		finishDial(err)
		return err
	}
	finishDial(nil)

	conf := &ssh.ClientConfig{
		User: c.User,
		Auth: []ssh.AuthMethod{
			ssh.PublicKeys(signer),
		},
		HostKeyCallback:   ssh.InsecureIgnoreHostKey(),
		HostKeyAlgorithms: []string{ssh.KeyAlgoED25519},
	}
	if c.attemptID != "" {
		conf.ClientVersion = "SSH-2.0-Go fly-attempt=" + c.attemptID
	}
	handshakeCtx, finishHandshake := tracing.StartSSHPhase(ctx, "handshake")
	defer func() { finishHandshake(err) }()
	handshake := trace.SpanFromContext(handshakeCtx)

	// NewClientConn has no context. Interrupt its I/O on cancellation.
	stop := context.AfterFunc(ctx, func() { _ = tcpConn.Close() })
	conn, chans, reqs, err := ssh.NewClientConn(tcpConn, tcpConn.RemoteAddr().String(), conf)
	var client *ssh.Client
	if err == nil {
		client = ssh.NewClient(conn, chans, reqs)
	}

	// Only hand off the connection if cancellation can no longer close it.
	if !stop() {
		if c.attemptID != "" {
			handshake.SetAttributes(attribute.String("ssh.handshake.close_observed", "local_cancel"))
		}

		return ctx.Err()
	}
	if err != nil {
		handshakeEOF := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
		if c.attemptID != "" {
			// Version exchange can return EOF on either a write or a read.
			switch {
			case handshakeEOF:
				handshake.SetAttributes(attribute.String("ssh.handshake.close_observed", "eof"))
			case errors.Is(err, net.ErrClosed):
				handshake.SetAttributes(attribute.String("ssh.handshake.close_observed", "local_closed"))
			}
		}

		err = tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorSSHHandshake)
		if retryEOF && handshakeEOF && ctx.Err() == nil {
			// The failed handshake closed its connection. Retry only before a session
			// exists, using the same address and a fresh SSH attempt ID.
			finishHandshake(err)
			return c.connect(ctx, false)
		}

		return err
	}
	c.conn = conn
	c.Client = client

	return nil
}

// SessionTarget selects where a session runs on the remote machine.
type SessionTarget struct {
	// Container names the container to run in. When empty, the machine decides
	// where the session lands.
	Container string

	// Machine runs the session in the machine's own namespace instead of in a
	// container. It is mutually exclusive with Container.
	Machine bool
}

func (t SessionTarget) validate() error {
	if t.Machine && t.Container != "" {
		return errors.New("session cannot target both a container and the machine")
	}

	return nil
}

func (c *Client) Shell(ctx context.Context, sessIO *SessionIO, cmd string, target SessionTarget) error {
	if err := target.validate(); err != nil {
		return err
	}
	ctx = tracing.WithSSHSession(ctx, cmd != "", sessIO.AllocPTY, target.Machine, target.Container != "")

	if c.Client == nil {
		if err := c.Connect(ctx); err != nil {
			return err
		}
	}
	ctx = tracing.WithSSHAttempt(ctx, c.attemptID)

	_, finishOpen := tracing.StartSSHPhase(ctx, "session_open")
	sess, err := c.Client.NewSession()
	if err != nil {
		err = tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorSSHSessionOpen)
		finishOpen(err)
		return err
	}
	finishOpen(nil)

	defer sess.Close()

	_, finishTarget := tracing.StartSSHPhase(ctx, "session_target")
	if err := setTarget(sess, target); err != nil {
		err = tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorSSHSessionTarget)
		finishTarget(err)
		return err
	}
	finishTarget(nil)

	return sessIO.attach(ctx, sess, cmd)
}

// setTarget tells the server where the session should run, which it reads as
// env on the session. Every kind of session says it the same way, so this is
// the one place that names the variables.
func setTarget(sess *ssh.Session, target SessionTarget) error {
	switch {
	case target.Machine:
		return sess.Setenv("FLY_SSH_MACHINE", "1")
	case target.Container != "":
		return sess.Setenv("FLY_SSH_CONTAINER", target.Container)
	}

	return nil
}

// SFTP opens an SFTP client against the session target: a container's
// filesystem, or the machine's own. The target has to be set on the session
// carrying the subsystem, and sftp.NewClient opens a session of its own with
// nothing set on it -- so the session is built here, where the target already
// gets set for shells.
//
// Closing the returned client closes that session with it.
func (c *Client) SFTP(ctx context.Context, target SessionTarget, opts ...sftp.ClientOption) (*sftp.Client, error) {
	if err := target.validate(); err != nil {
		return nil, err
	}

	if c.Client == nil {
		if err := c.Connect(ctx); err != nil {
			return nil, err
		}
	}

	sess, err := c.Client.NewSession()
	if err != nil {
		return nil, err
	}

	if err := setTarget(sess, target); err != nil {
		sess.Close()

		return nil, err
	}

	// Whatever the server has to say about a subsystem that never starts, it
	// says on stderr; the SFTP client would only report the silence that
	// follows.
	var stderr sessionStderr
	sess.Stderr = &stderr

	stdin, err := sess.StdinPipe()
	if err != nil {
		sess.Close()

		return nil, err
	}

	stdout, err := sess.StdoutPipe()
	if err != nil {
		sess.Close()

		return nil, err
	}

	if err := sess.RequestSubsystem("sftp"); err != nil {
		sess.Close()

		return nil, fmt.Errorf("request sftp subsystem: %w%s", err, stderr.reason())
	}

	client, err := sftp.NewClientPipe(stdout, sessionWriteCloser{stdin, sess}, opts...)
	if err != nil {
		sess.Close()

		return nil, fmt.Errorf("start sftp: %w%s", err, stderr.reason())
	}

	return client, nil
}

// sessionWriteCloser ties the session's life to the SFTP client's: pkg/sftp
// closes the stream it writes to when the client is closed, and the session
// that stream runs over has nothing left to do at that point.
type sessionWriteCloser struct {
	io.WriteCloser

	sess *ssh.Session
}

// Close closes both halves, reporting the first thing that actually went
// wrong. A session the server has already finished with closes as EOF on
// either half -- it hangs up as soon as it is done serving, which it may well
// do before the client gets here -- and that is the ordinary end of a transfer
// rather than a failure the caller can act on.
func (w sessionWriteCloser) Close() error {
	err := ignoreEOF(w.WriteCloser.Close())

	if cerr := ignoreEOF(w.sess.Close()); err == nil {
		err = cerr
	}

	return err
}

func ignoreEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return nil
	}

	return err
}

// sessionStderr collects a session's stderr, which the SSH library writes from
// its own goroutine while this one reads it.
type sessionStderr struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (s *sessionStderr) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.buf.Write(p)
}

// reason renders what the server said, ready to append to an error message.
func (s *sessionStderr) reason() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	if said := strings.TrimSpace(s.buf.String()); said != "" {
		return ": " + said
	}

	return ""
}
