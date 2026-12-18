package ssh

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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

// Ensure command acknowledgement is timed before OnStarted, so a later
// customer exit status does not turn successful setup into a protocol failure.
func TestSSHSetupEndsBeforeCommandExit(t *testing.T) {
	ctx, root, recorder := sshDiagnosticRecorder(t)
	defer root.End()
	client, signer := sshDiagnosticClient(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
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
			_ = req.Reply(true, nil)
			if req.Type == "exec" {
				_, _ = channel.SendRequest("exit-status", false, gossh.Marshal(struct{ Status uint32 }{17}))
				return
			}
		}
	}()
	client.Addr = listener.Addr().String()
	started := false
	acknowledged := false
	ackStatus := codes.Unset
	err = client.Shell(ctx, &SessionIO{AllocPTY: true, OnStarted: func() {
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
	<-done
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
			require.Contains(t, span.Attributes(), attribute.String("ssh.handshake.close_observed", "read_eof"))
			id := diagnosticAttr(span.Attributes(), "ssh.attempt.id")
			require.Len(t, id, 32)
			require.Contains(t, line, "fly-attempt="+id)
			return
		}
	}
	t.Fatal("missing handshake span")
}
