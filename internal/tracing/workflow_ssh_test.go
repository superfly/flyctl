package tracing

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"golang.org/x/crypto/ssh"
)

// Ensure actual SSH handshake failures retain bounded protocol causes while
// request spans continue to omit peer messages, credentials and algorithm lists.
func TestWorkflowSSHHandshakeDetails(t *testing.T) {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, want string }{
		{"authentication", "authentication_failed"},
		{"EOF", "eof"},
		{"algorithms", "algorithm_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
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
				if tc.name == "EOF" {
					_, _ = bufio.NewReader(conn).ReadString('\n')
					return
				}
				config := &ssh.ServerConfig{NoClientAuth: tc.name != "authentication"}
				config.PublicKeyCallback = func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
					return nil, errors.New("private authentication detail")
				}
				if tc.name == "algorithms" {
					config.KeyExchanges = []string{"diffie-hellman-group14-sha256"}
				}
				config.AddHostKey(signer)
				_, _, _, _ = ssh.NewServerConn(conn, config)
			}()
			config := &ssh.ClientConfig{User: "private-user", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 5 * time.Second}
			if tc.name == "algorithms" {
				config.KeyExchanges = []string{"curve25519-sha256"}
			}
			_, err = ssh.Dial("tcp", listener.Addr().String(), config)
			if err == nil {
				t.Fatal("handshake unexpectedly succeeded")
			}
			<-done
			recorder := tracetest.NewSpanRecorder()
			provider := trace.NewTracerProvider(trace.WithSpanProcessor(recorder))
			ctx, span := provider.Tracer("test").Start(context.Background(), "workflow.connect_ssh")
			finishWorkflowSpan(ctx, span, WithWorkflowErrorFallback(err, WorkflowErrorSSHHandshake))
			got := recorder.Ended()[0]
			typ := "ssh_protocol"
			if tc.name == "EOF" {
				typ = "eof"
			}
			if attrValue(got.Attributes(), "ssh.error.code") != tc.want || attrValue(got.Attributes(), "error.type") != typ {
				t.Fatal(got.Attributes())
			}
			if len(got.Attributes()) != 3 || len(got.Events()) != 0 || got.Status().Description != "workflow operation failed" {
				t.Fatal("unexpected exported diagnostics", got)
			}
		})
	}
}

// Ensure channel reasons are allowlisted and unrelated, canceled or joined
// errors cannot borrow a protocol cause from one error branch.
func TestWorkflowSSHDetailBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"channel capacity", WithWorkflowErrorFallback(&ssh.OpenChannelError{Reason: ssh.ResourceShortage, Message: "private peer detail"}, WorkflowErrorSSHSessionOpen), "resource_shortage"},
		{"unknown channel reason", WithWorkflowErrorFallback(&ssh.OpenChannelError{Reason: 999, Message: "private"}, WorkflowErrorSSHSessionOpen), "unknown"},
		{"non SSH EOF", fmt.Errorf("private: %w", io.EOF), ""},
		{"joined", errors.Join(WithWorkflowErrorFallback(io.EOF, WorkflowErrorSSHHandshake), errors.New("private")), ""},
		{"canceled", WithWorkflowErrorFallback(context.Canceled, WorkflowErrorSSHHandshake), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attrs := workflowErrorDetails(tc.err)
			if attrValue(attrs, "ssh.channel_open.reason") != tc.want {
				t.Fatal(attrs)
			}
			if tc.name == "non SSH EOF" {
				if len(attrs) != 1 || attrValue(attrs, "error.type") != "eof" {
					t.Fatal(attrs)
				}
				return
			}
			if tc.want == "" && len(attrs) != 0 {
				t.Fatal(attrs)
			}
			if tc.want != "" && (len(attrs) != 3 || attrValue(attrs, "ssh.error.code") != "channel_refused") {
				t.Fatal(attrs)
			}
		})
	}
}
