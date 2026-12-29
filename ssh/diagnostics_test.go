package ssh

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/tracing"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	gossh "golang.org/x/crypto/ssh"
)

// Ensure real failed handshakes carry a fresh pre-authentication join ID even
// when the same certificate is reused, without exporting private credentials.
func TestSSHConnectionDiagnostics(t *testing.T) {
	ctx, root, recorder := sshDiagnosticRecorder(t)
	defer root.End()
	client, signer := sshDiagnosticClient(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	ids := make(chan string, 2)
	done := make(chan struct{})
	go func() {
		defer close(done)
		config := &gossh.ServerConfig{PublicKeyCallback: func(conn gossh.ConnMetadata, _ gossh.PublicKey) (*gossh.Permissions, error) {
			ids <- strings.TrimPrefix(string(conn.ClientVersion()), "SSH-2.0-Go fly-attempt=")
			return nil, errors.New("private-authentication-detail")
		}}
		config.AddHostKey(signer)
		for range 2 {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			_, _, _, _ = gossh.NewServerConn(conn, config)
			_ = conn.Close()
		}
	}()
	client.Addr = listener.Addr().String()
	for range 2 {
		require.Error(t, client.Connect(ctx))
	}
	<-done
	first, second := <-ids, <-ids
	require.Len(t, first, 32)
	require.Len(t, second, 32)
	require.NotEqual(t, first, second)
	var handshakes int
	for _, span := range recorder.Ended() {
		require.Empty(t, span.Events())
		payload, err := json.Marshal(span.Attributes())
		require.NoError(t, err)
		require.NotContains(t, string(payload), "private-")
		if span.Name() == "ssh.handshake" {
			handshakes++
			require.Contains(t, span.Attributes(), attribute.String("ssh.certificate.validity", "valid"))
			require.Contains(t, span.Attributes(), attribute.String("ssh.certificate.clock", "client"))
			require.Contains(t, span.Attributes(), attribute.String("ssh.error.code", "authentication_failed"))
			require.Equal(t, codes.Error, span.Status().Code)
			id := diagnosticAttr(span.Attributes(), "ssh.attempt.id")
			require.Contains(t, []string{first, second}, id)
		}
	}
	require.Equal(t, 2, handshakes)
}

func sshDiagnosticServer(t *testing.T, handle func(gossh.Channel, *gossh.Request)) *Client {
	t.Helper()
	client, signer := sshDiagnosticClient(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		config := &gossh.ServerConfig{NoClientAuth: true}
		config.AddHostKey(signer)
		_, channels, requests, err := gossh.NewServerConn(conn, config)
		if err != nil {
			return
		}
		go gossh.DiscardRequests(requests)
		request, ok := <-channels
		if !ok {
			return
		}
		channel, reqs, err := request.Accept()
		if err != nil {
			return
		}
		defer channel.Close()
		for req := range reqs {
			if req.Type == "exec" || req.Type == "shell" {
				handle(channel, req)
				return
			}
			_ = req.Reply(true, nil)
		}
	}()
	client.Addr = listener.Addr().String()
	t.Cleanup(func() {
		_ = client.Close()
		_ = listener.Close()
		<-done
	})

	return client
}

// Ensure command acknowledgement is timed before OnStarted, so a later
// customer exit status does not turn successful setup into a protocol failure.
func TestSSHSetupEndsBeforeCommandExit(t *testing.T) {
	ctx, root, recorder := sshDiagnosticRecorder(t)
	defer root.End()
	client := sshDiagnosticServer(t, func(channel gossh.Channel, req *gossh.Request) {
		_ = req.Reply(true, nil)
		_, _ = channel.SendRequest("exit-status", false, gossh.Marshal(struct{ Status uint32 }{17}))
	})
	started := false
	acknowledged := false
	ackStatus := codes.Unset
	err := client.Shell(ctx, &SessionIO{AllocPTY: true, OnStarted: func() {
		started = true
		for _, span := range recorder.Ended() {
			if span.Name() == "ssh.exec_request" {
				acknowledged = true
				ackStatus = span.Status().Code
			}
		}
	}}, "private-command private-argument", SessionTarget{Container: "private-container"})
	var exit *gossh.ExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, 17, exit.ExitStatus())
	require.True(t, started)
	require.True(t, acknowledged)
	require.Equal(t, codes.Ok, ackStatus)
	names := make(map[string]bool)
	for _, span := range recorder.Ended() {
		names[span.Name()] = true
		require.NotEqual(t, codes.Error, span.Status().Code)
		require.Empty(t, span.Events())
		if strings.HasPrefix(span.Name(), "ssh.session_") || span.Name() == "ssh.exec_request" {
			require.Contains(t, span.Attributes(), attribute.String("ssh.session.mode", "exec"))
			require.Contains(t, span.Attributes(), attribute.String("ssh.session.target", "container"))
			require.Contains(t, span.Attributes(), attribute.Bool("ssh.session.pty", true))
		}
		payload, err := json.Marshal(span.Attributes())
		require.NoError(t, err)
		require.NotContains(t, string(payload), "private-")
	}
	for _, name := range []string{"ssh.credentials", "ssh.dial", "ssh.handshake", "ssh.session_open", "ssh.session_target", "ssh.pty", "ssh.exec_request"} {
		require.True(t, names[name], name)
	}
}

// Ensure a working shell that closes without a reply contributes neither a
// startup failure nor the duration of the interactive session to setup timing.
func TestSSHShellWithoutReply(t *testing.T) {
	for name, pty := range map[string]bool{"plain": false, "pty": true} {
		t.Run(name, func(t *testing.T) {
			ctx, root, recorder := sshDiagnosticRecorder(t)
			client := sshDiagnosticServer(t, func(channel gossh.Channel, _ *gossh.Request) {
				_, _ = io.WriteString(channel, "shell output")
			})
			var output bytes.Buffer
			s := &SessionIO{AllocPTY: pty, Stdout: testWriteCloser{&output}}
			err := client.Shell(ctx, s, "", SessionTarget{})
			root.End()
			require.NoError(t, err)
			require.Equal(t, "shell output", output.String())
			spans := recorder.Ended()
			session := spans[len(spans)-1]
			require.Equal(t, "closed_without_reply", diagnosticAttr(session.Attributes(), "ssh.shell.result"))
			require.Empty(t, diagnosticAttr(session.Attributes(), "ssh.exec.result"))
			for _, span := range spans {
				require.NotEqual(t, "ssh.shell_request", span.Name())
				require.NotEqual(t, codes.Error, span.Status().Code)
			}
		})
	}
}

func sshDiagnosticClient(t *testing.T) (*Client, gossh.Signer) {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := gossh.NewSignerFromKey(private)
	require.NoError(t, err)
	cert := &gossh.Certificate{Key: signer.PublicKey(), CertType: gossh.UserCert, KeyId: "private-key-id", ValidPrincipals: []string{"private-user"}, ValidAfter: uint64(time.Now().Add(-time.Minute).Unix()), ValidBefore: uint64(time.Now().Add(time.Hour).Unix())}
	require.NoError(t, cert.SignCert(rand.Reader, signer))

	return &Client{User: "private-user", Certificate: string(gossh.MarshalAuthorizedKey(cert)), PrivateKey: string(MarshalED25519PrivateKey(private, "private-comment")), Dial: (&net.Dialer{Timeout: 5 * time.Second}).DialContext}, signer
}

func sshDiagnosticRecorder(t *testing.T) (context.Context, trace.Span, *tracetest.SpanRecorder) {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previous); _ = provider.Shutdown(context.Background()) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	ctx, span := provider.Tracer("test").Start(ctx, "workflow.ssh")

	return ctx, span, recorder
}

func diagnosticAttr(attrs []attribute.KeyValue, key string) string {
	for _, attr := range attrs {
		if string(attr.Key) == key {
			return attr.Value.AsString()
		}
	}

	return ""
}

// Ensure a peer closing after the client identification can be correlated with
// the server's observation without mistaking it for local cancellation.
func TestSSHHandshakeReadEOF(t *testing.T) {
	ctx, root, recorder := sshDiagnosticRecorder(t)
	defer root.End()
	client, _ := sshDiagnosticClient(t)
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	require.NoError(t, left.SetDeadline(time.Now().Add(3*time.Second)))
	client.Dial = func(context.Context, string, string) (net.Conn, error) { return left, nil }
	banner := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(right).ReadString('\n')
		banner <- line
		_ = right.Close()
	}()
	require.Error(t, client.Connect(ctx))
	line := <-banner
	for _, span := range recorder.Ended() {
		if span.Name() == "ssh.handshake" {
			require.Contains(t, span.Attributes(), attribute.String("ssh.handshake.close_observed", "eof"))
			id := diagnosticAttr(span.Attributes(), "ssh.attempt.id")
			require.Len(t, id, 32)
			require.Contains(t, line, "fly-attempt="+id)
			return
		}
	}
	t.Fatal("missing handshake span")
}

type writeEOFConn struct{ net.Conn }

func (writeEOFConn) Write([]byte) (int, error) { return 0, io.EOF }

// Ensure an EOF writing the client banner isn't attributed to a read.
func TestSSHHandshakeWriteEOF(t *testing.T) {
	ctx, root, recorder := sshDiagnosticRecorder(t)
	defer root.End()
	client, _ := sshDiagnosticClient(t)
	local, peer := net.Pipe()
	defer peer.Close()
	client.Dial = func(context.Context, string, string) (net.Conn, error) { return writeEOFConn{local}, nil }
	require.ErrorIs(t, client.Connect(ctx), io.EOF)
	for _, span := range recorder.Ended() {
		if span.Name() == "ssh.handshake" {
			require.Equal(t, "eof", diagnosticAttr(span.Attributes(), "ssh.handshake.close_observed"))
			return
		}
	}
	t.Fatal("missing handshake span")
}

// Ensure a reply after cancellation cannot mark the session started or
// change its result, even if attachPipes hasn't returned yet.
func TestSSHPendingRequestCancellation(t *testing.T) {
	for _, tc := range []struct {
		mode, cmd, result string
		code              tracing.WorkflowErrorCode
		cancelAtReply     bool
	}{
		{"shell", "", "canceled", tracing.WorkflowErrorCanceled, false},
		{"exec", "private-command", "canceled", tracing.WorkflowErrorCanceled, false},
		{"exec", "private-command", "deadline", tracing.WorkflowErrorDeadlineExceeded, false},
		{"shell", "", "canceled", tracing.WorkflowErrorCanceled, true},
		{"exec", "private-command", "canceled", tracing.WorkflowErrorCanceled, true},
	} {
		name := tc.mode + "/" + tc.result
		if tc.cancelAtReply {
			name += "_at_reply"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, root, recorder := sshDiagnosticRecorder(t)
				ctx, _ = tracing.NewSSHAttempt(ctx)
				ctx, cancel := context.WithTimeout(ctx, time.Second)
				defer cancel()
				reply := make(chan struct{})
				beforeReply := func() { <-reply }
				if tc.cancelAtReply {
					beforeReply = cancel
				}
				client := &gossh.Client{Conn: delayedReplyConn{beforeReply: beforeReply}}
				sess, err := client.NewSession()
				require.NoError(t, err)
				started := false
				s := &SessionIO{OnStarted: func() { started = true }}
				done := make(chan error, 1)
				go func() { done <- s.attach(ctx, sess, tc.cmd) }()
				synctest.Wait()
				if !tc.cancelAtReply && tc.code == tracing.WorkflowErrorCanceled {
					cancel()
				}
				err = <-done
				spans := recorder.Ended()
				close(reply)
				synctest.Wait()

				require.Equal(t, tc.code, tracing.WorkflowErrorCodeFor(err))
				require.ErrorContains(t, err, "the remote process may still be running")
				if tc.mode == "exec" {
					require.Len(t, spans, 1)
					require.Equal(t, "ssh.exec_request", spans[0].Name())
					require.Equal(t, tc.code.String(), diagnosticAttr(spans[0].Attributes(), "workflow.error.code"))
				} else {
					require.Empty(t, spans)
				}
				require.False(t, started)
				root.End()
				spans = recorder.Ended()
				require.Equal(t, tc.result, diagnosticAttr(spans[len(spans)-1].Attributes(), "ssh."+tc.mode+".result"))
				require.Len(t, spans, len(recorder.Started()))
			})
		})
	}
}

type delayedReplyConn struct {
	gossh.Conn
	beforeReply func()
}

func (c delayedReplyConn) OpenChannel(string, []byte) (gossh.Channel, <-chan *gossh.Request, error) {
	requests := make(chan *gossh.Request)
	close(requests)

	return delayedReplyChannel{beforeReply: c.beforeReply}, requests, nil
}

type delayedReplyChannel struct {
	gossh.Channel
	beforeReply func()
}

func (c delayedReplyChannel) SendRequest(string, bool, []byte) (bool, error) {
	c.beforeReply()

	return true, nil
}

func (delayedReplyChannel) CloseWrite() error     { return nil }
func (delayedReplyChannel) Stderr() io.ReadWriter { return nil }
