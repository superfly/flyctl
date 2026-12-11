package tracing

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/crypto/ssh"
)

type sshContextKey struct{}

type sshContext struct {
	attempt string
	attrs   []attribute.KeyValue
}

// WithSSHSession records fixed session context, never the requested command,
// container name, terminal value or user identity.
func WithSSHSession(ctx context.Context, exec, pty, machine, container bool) context.Context {
	mode, target := "shell", "default"
	if exec {
		mode = "exec"
	}
	if machine {
		target = "machine"
	} else if container {
		target = "container"
	}

	return withSSHAttributes(ctx, attribute.String("ssh.session.mode", mode), attribute.Bool("ssh.session.pty", pty), attribute.String("ssh.session.target", target))
}

// NewSSHAttempt creates an ephemeral connection join handle. The server treats
// the advertised ID as client-claimed correlation, never authenticated identity.
func NewSSHAttempt(ctx context.Context) (context.Context, string) {
	if !trace.SpanFromContext(ctx).IsRecording() {
		return ctx, ""
	}
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return ctx, ""
	}
	id := hex.EncodeToString(value[:])

	return WithSSHAttempt(ctx, id), id
}

func WithSSHAttempt(ctx context.Context, id string) context.Context {
	if len(id) != 32 {
		return ctx
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return ctx
		}
	}
	metadata, _ := ctx.Value(sshContextKey{}).(sshContext)
	metadata.attempt = id
	ctx = context.WithValue(ctx, sshContextKey{}, metadata)

	return withSSHAttributes(ctx, attribute.String("ssh.attempt.id", id))
}

// WithSSHCertificate records coarse validity relative to this client's clock.
// No certificate timestamps, principals, serials or key material are exported.
func WithSSHCertificate(ctx context.Context, cert *ssh.Certificate, now time.Time) context.Context {
	validity, lifetime := "valid", "hour_or_more"
	seconds := now.Unix()
	if seconds < 0 {
		return ctx
	}
	n := uint64(seconds)
	switch {
	case cert.ValidAfter > cert.ValidBefore:
		validity, lifetime = "invalid_interval", "unknown"
	case n < cert.ValidAfter:
		validity, lifetime = "not_yet_valid", "not_yet_valid"
	case cert.ValidBefore != ssh.CertTimeInfinity && n >= cert.ValidBefore:
		validity, lifetime = "expired", "expired"
	case cert.ValidBefore == ssh.CertTimeInfinity:
		lifetime = "unbounded"
	case cert.ValidBefore-n < 60:
		lifetime = "under_minute"
	case cert.ValidBefore-n < 300:
		lifetime = "under_five_minutes"
	case cert.ValidBefore-n < 3600:
		lifetime = "under_hour"
	}

	return withSSHAttributes(ctx, attribute.String("ssh.certificate.validity", validity), attribute.String("ssh.certificate.remaining_lifetime", lifetime), attribute.String("ssh.certificate.clock", "client"))
}

func withSSHAttributes(ctx context.Context, attrs ...attribute.KeyValue) context.Context {
	metadata, _ := ctx.Value(sshContextKey{}).(sshContext)
	metadata.attrs = append(append([]attribute.KeyValue(nil), metadata.attrs...), attrs...)
	trace.SpanFromContext(ctx).SetAttributes(attrs...)
	return context.WithValue(ctx, sshContextKey{}, metadata)
}

// StartSSHPhase times setup only; it uses the same redaction as command
// workflows and ends before the remote command's exit can affect its status.
func StartSSHPhase(ctx context.Context, phase string) (context.Context, func(error)) {
	metadata, _ := ctx.Value(sshContextKey{}).(sshContext)
	if metadata.attempt == "" || !trace.SpanFromContext(ctx).SpanContext().IsValid() {
		return ctx, func(error) {}
	}
	switch phase {
	case "credentials", "dial", "agent_connect", "tunnel_connect", "handshake", "session_open", "session_target", "pty", "shell_request", "exec_request":
	default:
		return ctx, func(error) {}
	}
	ctx, span := CMDSpan(ctx, "ssh."+phase)
	span.SetAttributes(metadata.attrs...)
	var once sync.Once

	return ctx, func(err error) { once.Do(func() { finishWorkflowSpan(ctx, span, err) }) }
}
