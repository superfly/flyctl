package ssh

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"time"

	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/tracing"
	gossh "golang.org/x/crypto/ssh"
)

type testWriteCloser struct {
	io.Writer
}

func (testWriteCloser) Close() error {
	return nil
}

type gatedReader struct {
	ready  <-chan struct{}
	reader io.Reader
}

func (r *gatedReader) Read(p []byte) (int, error) {
	<-r.ready

	return r.reader.Read(p)
}

func TestSessionIOAttachPipesWaitsForOutput(t *testing.T) {
	const expected = "short-lived command output\n"

	outputReady := make(chan struct{})
	runCalled := make(chan struct{})
	result := make(chan error, 1)
	var stdout bytes.Buffer

	sessIO := &SessionIO{
		Stdout: testWriteCloser{Writer: &stdout},
		Stderr: testWriteCloser{Writer: io.Discard},
	}

	go func() {
		result <- sessIO.attachPipes(
			context.Background(),
			testWriteCloser{Writer: io.Discard},
			&gatedReader{ready: outputReady, reader: strings.NewReader(expected)},
			strings.NewReader(""),
			func() error {
				close(runCalled)

				return nil
			},
		)
	}()

	<-runCalled
	select {
	case err := <-result:
		t.Fatalf("attachPipes returned before stdout was drained: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(outputReady)
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("attachPipes returned an error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("attachPipes did not return after stdout was drained")
	}

	if got := stdout.String(); got != expected {
		t.Fatalf("stdout = %q, want %q", got, expected)
	}
}

func TestSessionIOAttachPipesHidesRejectedCommand(t *testing.T) {
	sessIO := &SessionIO{}
	cmd := `sqlite3 /data/app.db "SELECT * FROM users WHERE email = 'someone@example.com'"`
	err := sessIO.attachPipes(context.Background(), testWriteCloser{Writer: io.Discard}, strings.NewReader(""), strings.NewReader(""),
		func() error { return fmt.Errorf("ssh: command %v failed", cmd) })
	if !errors.Is(err, ErrExecRejected) || strings.Contains(err.Error(), "sqlite3") {
		t.Fatalf("err = %v, want ErrExecRejected without the command", err)
	}
}

// Ensure forced close still warns that the process may run and records cancellation in the workflow.
func TestSessionIOForcedCloseIsNotASilentCancel(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	cause := fmt.Errorf("interrupt signal received: %w", context.Canceled) // like signal.NotifyContext
	cancel(cause)
	sessIO := &SessionIO{}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	err := sessIO.attachPipes(ctx, testWriteCloser{Writer: io.Discard}, strings.NewReader(""), strings.NewReader(""),
		func() error { <-release; return nil })
	// The CLI prints nothing and exits 127 for context.Canceled; this error
	// must still be shown so the user knows the remote process may be running.
	if errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v must not wrap context.Canceled", err)
	}
	if !strings.Contains(err.Error(), "interrupt signal received") {
		t.Fatalf("err = %v, want the cancel cause in the message", err)
	}
	// It is marked for Sentry instead, which goes by the mark, not the text.
	if tracing.WorkflowErrorCodeFor(err) != tracing.WorkflowErrorCanceled {
		t.Fatal("forced close did not retain the cancellation code")
	}
	if !flyerr.IsExpected(err) {
		t.Fatalf("err = %v, want it marked expected", err)
	}
}

func TestSessionIOForcedCloseByDeadlineIsReported(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	sessIO := &SessionIO{}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	err := sessIO.attachPipes(ctx, testWriteCloser{Writer: io.Discard}, strings.NewReader(""), strings.NewReader(""),
		func() error { <-release; return nil })
	if err == nil || flyerr.IsExpected(err) {
		t.Fatalf("err = %v, want an error that is not marked expected", err)
	}
}

// Ensure refused exec, shell, and PTY requests retain their distinct operation
// codes. A refused exec request still omits the user's command.
func TestSessionIOHidesCommandRejectedByServer(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	serverConfig := &gossh.ServerConfig{NoClientAuth: true}
	serverConfig.AddHostKey(signer)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })

	pending := make(chan struct{})
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		_, channels, requests, err := gossh.NewServerConn(conn, serverConfig)
		if err != nil {
			return
		}
		go gossh.DiscardRequests(requests)

		for newChannel := range channels {
			channel, channelRequests, err := newChannel.Accept()
			if err != nil {
				return
			}
			go func() {
				for req := range channelRequests {
					if req.Type == "exec" && strings.Contains(string(req.Payload), "close-before-reply") {
						_ = channel.Close()

						return
					}
					if req.Type == "exec" && strings.Contains(string(req.Payload), "wait-for-cancel") {
						close(pending)
						continue
					}
					_ = req.Reply(false, nil)
				}
			}()
		}
	}()

	client, err := gossh.Dial("tcp", listener.Addr().String(), &gossh.ClientConfig{
		User:            "root",
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })

	t.Run("exec closes before reply", func(t *testing.T) {
		sess, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		err = (&SessionIO{}).attach(t.Context(), sess, "close-before-reply")
		if !errors.Is(err, io.EOF) || tracing.WorkflowErrorCodeFor(err) != tracing.WorkflowErrorSSHExecStart {
			t.Fatalf("want an exec start failure wrapping EOF, got %v", err)
		}
		if !strings.Contains(err.Error(), "may still have run") {
			t.Fatalf("want a warning that the command may still have run, got %v", err)
		}
	})

	for _, tc := range []struct {
		name, command string
		pty           bool
		code          tracing.WorkflowErrorCode
	}{
		{"exec", "private-command secret-argument", false, tracing.WorkflowErrorSSHExecStart},
		{"shell", "", false, tracing.WorkflowErrorSSHShellStart},
		{"PTY", "", true, tracing.WorkflowErrorSSHPTYRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess, err := client.NewSession()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sess.Close() })
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			ctx, span := provider.Tracer("test").Start(ctx, "open_session")
			// The server leaves rejected channels open. With output attached,
			// waiting for it to close first would hang even past the deadline.
			sessionIO := &SessionIO{AllocPTY: tc.pty, Stdout: testWriteCloser{io.Discard}, Stderr: testWriteCloser{io.Discard}}
			timer := time.AfterFunc(5*time.Second, func() { _ = client.Close() })
			err = sessionIO.attach(ctx, sess, tc.command)
			if !timer.Stop() {
				t.Fatal("timed out draining a rejected request")
			}
			span.End()
			attrs := recorder.Ended()[0].Attributes()
			if tc.name == "PTY" {
				if len(attrs) != 0 {
					t.Fatalf("unexpected request attributes: %v", attrs)
				}
			} else if len(attrs) != 1 || string(attrs[0].Key) != "ssh."+tc.name+".result" || attrs[0].Value.AsString() != "rejected" {
				t.Fatalf("unexpected %s attributes: %v", tc.name, attrs)
			}
			if tracing.WorkflowErrorCodeFor(err) != tc.code {
				t.Fatalf("wrong workflow code for refused %s: %v", tc.name, err)
			}
			if tc.name == "exec" && (!errors.Is(err, ErrExecRejected) || strings.Contains(err.Error(), tc.command)) {
				t.Fatalf("err = %v, want ErrExecRejected without the command", err)
			}
		})
	}
	t.Run("cancel pending exec", func(t *testing.T) {
		sess, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		recorder := tracetest.NewSpanRecorder()
		provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
		ctx, span := provider.Tracer("test").Start(t.Context(), "open_session")
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		go func() {
			select {
			case <-pending:
				cancel()
			case <-ctx.Done():
			}
		}()
		err = (&SessionIO{}).attach(ctx, sess, "wait-for-cancel")
		span.End()
		attrs := recorder.Ended()[0].Attributes()
		if err == nil || len(attrs) != 1 || attrs[0].Key != "ssh.exec.result" || attrs[0].Value.AsString() != "canceled" {
			t.Fatalf("error=%v attributes=%v", err, attrs)
		}
	})

}

// Ensure channel failures and other command text cannot masquerade as a rejected exec request.
func TestExecRequestResult(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{nil, "accepted"}, {io.EOF, "closed"}, {context.Canceled, "canceled"}, {context.DeadlineExceeded, "deadline"},
		{errors.New("ssh: command different failed"), "other"}, {errors.New("ssh: command private failed"), "rejected"},
	} {
		if got := requestResult(tc.err, "private"); got != tc.want {
			t.Fatalf("got %q, want %q", got, tc.want)
		}
	}
}
