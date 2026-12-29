package tracing

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"golang.org/x/crypto/ssh"
)

// Ensure validity follows the client's clock and exact expiration boundaries,
// while remaining lifetime is exported only as a coarse fixed bucket.
func TestSSHCertificateDiagnosticBounds(t *testing.T) {
	for _, tc := range []struct {
		after, before    uint64
		validity, bucket string
	}{
		{900, 1000, "expired", "expired"},
		{1001, 2000, "not_yet_valid", "not_yet_valid"},
		{2000, 1000, "invalid_interval", "unknown"},
		{900, 1059, "valid", "under_minute"},
		{900, 1060, "valid", "under_five_minutes"},
		{900, 1300, "valid", "under_hour"},
		{900, 4600, "valid", "hour_or_more"},
		{900, ssh.CertTimeInfinity, "valid", "unbounded"},
	} {
		t.Run(tc.validity+tc.bucket, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			ctx, span := provider.Tracer("test").Start(t.Context(), "certificate")
			WithSSHCertificate(ctx, &ssh.Certificate{ValidAfter: tc.after, ValidBefore: tc.before, ValidPrincipals: []string{"private-principal"}, KeyId: "private-key-id"}, time.Unix(1000, 0))
			span.End()
			attrs := recorder.Ended()[0].Attributes()
			require.Len(t, attrs, 3)
			require.Equal(t, tc.validity, attrValue(attrs, "ssh.certificate.validity"))
			require.Equal(t, tc.bucket, attrValue(attrs, "ssh.certificate.remaining_lifetime"))
		})
	}
}

// Ensure later command errors cannot overwrite a successful setup span, and
// unrecognized phase names cannot export a command or other private value.
func TestSSHSetupPhaseCompletion(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previous); _ = provider.Shutdown(context.Background()) })
	ctx, parent := provider.Tracer("test").Start(t.Context(), "workflow")
	defer parent.End()
	ctx, _ = NewSSHAttempt(ctx)
	_, finish := StartSSHPhase(ctx, "exec_request")
	finish(nil)
	finish(errors.New("private-command-failure"))
	_, finish = StartSSHPhase(ctx, "private-command")
	finish(errors.New("private-error"))
	got := recorder.Ended()
	require.Len(t, got, 1)
	require.Equal(t, "ssh.exec_request", got[0].Name())
	require.Equal(t, codes.Ok, got[0].Status().Code)
	require.Empty(t, got[0].Events())
}
