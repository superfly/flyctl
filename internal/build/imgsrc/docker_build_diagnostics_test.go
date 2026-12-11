package imgsrc

import (
	"bufio"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	dockerclient "github.com/docker/docker/client"
	"github.com/moby/buildkit/client"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/iostreams"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Ensure a real Docker error followed by a successful attempt keeps distinct
// backend, phase and outcome, without copying the error body into attributes.
func TestDockerBuildAttemptDiagnostics(t *testing.T) {
	recorder := dockerDiagnosticRecorder(t)
	t.Setenv("DOCKER_BUILDKIT", "false")
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\n"), 0600))
	var failed atomic.Bool
	failed.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("Builder-Version", "1")
			_, _ = io.WriteString(w, "OK")
		case strings.HasSuffix(r.URL.Path, "/info"):
			_, _ = io.WriteString(w, `{"ServerVersion":"test","OSType":"linux","Architecture":"amd64"}`)
		case strings.HasSuffix(r.URL.Path, "/build"):
			if failed.Load() {
				_, _ = io.WriteString(w, `{"errorDetail":{"message":"private-token https://user:secret@customer.example/path?signature=private"},"error":"private-token"}`)
			} else {
				_, _ = io.WriteString(w, `{"aux":{"ID":"sha256:built"}}`)
			}
		case strings.Contains(r.URL.Path, "/images/"):
			_, _ = io.WriteString(w, `{"Id":"sha256:built","Size":1,"Config":{}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	factory := &dockerClientFactory{mode: DockerDaemonTypeRemote, remote: true, usedWireguard: true,
		buildFn: func(context.Context, *build) (*dockerclient.Client, error) {
			return dockerclient.NewClientWithOpts(dockerclient.WithHost(server.URL), dockerclient.WithVersion("1.43"))
		},
	}
	ctx := config.NewContext(t.Context(), &config.Config{Tokens: &tokens.Tokens{}})
	streams, _, _, _ := iostreams.Test()
	ctx = iostreams.NewContext(ctx, streams)
	opts := ImageOptions{WorkingDir: dir, DockerfilePath: filepath.Join(dir, "Dockerfile")}
	_, _, err := (&dockerfileBuilder{}).Run(ctx, factory, streams, opts, newFailedBuild())
	require.ErrorContains(t, err, "private-token")
	failed.Store(false)
	_, _, err = (&dockerfileBuilder{}).Run(ctx, factory, streams, opts, newFailedBuild())
	require.NoError(t, err)
	var attempts []sdktrace.ReadOnlySpan
	for _, span := range recorder.Ended() {
		if span.Name() == "dockerfile_builder" {
			attempts = append(attempts, span)
		}
	}
	require.Len(t, attempts, 2)
	first, second := dockerDiagnosticAttributes(attempts[0]), dockerDiagnosticAttributes(attempts[1])
	require.Equal(t, "remote_docker", first["builder.backend"])
	require.Equal(t, "wireguard", first["builder.transport"])
	require.Equal(t, "classic_build", first["builder.phase"])
	require.Equal(t, "error", first["builder.outcome"])
	require.Equal(t, "unknown", first["builder.error.code"])
	require.Equal(t, "complete", second["builder.phase"])
	require.Equal(t, "success", second["builder.outcome"])
	require.NotContains(t, second, "builder.error.code")
	require.NotEqual(t, first["builder.attempt.id"], second["builder.attempt.id"])
	for _, attrs := range []map[string]string{first, second} {
		for key, value := range attrs {
			if strings.HasPrefix(key, "builder.") {
				require.NotContains(t, value, "private")
				require.NotContains(t, value, "customer.example")
			}
		}
	}
}

// Ensure the actual HTTP upgrade boundary reports refusal status or recovered
// EOF retries, while returning the original error and preserving retry limits.
func TestDockerBuildUpgradeDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name     string
		refusal  int
		eofFirst bool
	}{
		{name: "refused", refusal: http.StatusForbidden},
		{name: "recovered EOF", eofFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := dockerDiagnosticRecorder(t)
			ctx, parent := otel.Tracer("test").Start(t.Context(), "dockerfile_builder")
			defer parent.End()
			ctx = context.WithValue(ctx, dockerBuildAttemptKey{}, parent.SpanContext())
			calls := 0
			docker, err := dockerclient.NewClientWithOpts(dockerclient.WithHost("https://builder.fly.dev"), dockerclient.WithDialContext(func(context.Context, string, string) (net.Conn, error) {
				calls++
				if tc.eofFirst && calls == 1 {
					return nil, io.EOF
				}
				client, server := net.Pipe()
				go func() {
					defer server.Close()
					if _, err := http.ReadRequest(bufio.NewReader(server)); err != nil {
						return
					}
					code := tc.refusal
					if code == 0 {
						code = http.StatusSwitchingProtocols
					}
					_, _ = fmt.Fprintf(server, "HTTP/1.1 %d %s\r\nConnection: Upgrade\r\nUpgrade: h2c\r\nContent-Length: 0\r\n\r\n", code, http.StatusText(code))
				}()

				return client, nil
			}))
			require.NoError(t, err)
			t.Cleanup(func() { _ = docker.Close() })
			conn, err := dialDockerBuildkit(ctx, docker, "private-app", func() string { return "private-token" })
			if tc.refusal != 0 {
				require.EqualError(t, err, "unable to upgrade to h2c, received 403")
				require.Equal(t, 1, calls)
			} else {
				require.NoError(t, err)
				require.NoError(t, conn.Close())
				require.Equal(t, 2, calls)
			}
			var spans []sdktrace.ReadOnlySpan
			for _, span := range recorder.Ended() {
				if span.Name() == "docker_buildkit_upgrade" {
					spans = append(spans, span)
				}
			}
			require.Len(t, spans, 1)
			attrs := dockerDiagnosticAttributes(spans[0])
			require.Equal(t, parent.SpanContext().SpanID().String(), attrs["builder.attempt.id"])
			require.Equal(t, "buildkit_upgrade", attrs["builder.phase"])
			require.Equal(t, "https", attrs["builder.transport"])
			if tc.refusal != 0 {
				require.Equal(t, "http_upgrade_refused", attrs["builder.error.code"])
				require.Equal(t, "403", attrs["builder.upgrade.http_status_code"])
			} else {
				require.Equal(t, "success", attrs["builder.outcome"])
				require.Equal(t, "2", attrs["builder.upgrade.attempts"])
				require.NotContains(t, attrs, "builder.error.code")
			}
			for _, value := range attrs {
				require.NotContains(t, value, "private")
			}
		})
	}
}

// Ensure BuildKit's real asynchronous gRPC dial retains the owning Dockerfile
// attempt even though gRPC replaces the caller's context with its own.
func TestDockerBuildUpgradeGRPCCorrelation(t *testing.T) {
	recorder := dockerDiagnosticRecorder(t)
	ctx, parent := otel.Tracer("test").Start(t.Context(), "dockerfile_builder")
	defer parent.End()
	ctx = context.WithValue(ctx, dockerBuildAttemptKey{}, parent.SpanContext())
	docker, err := dockerclient.NewClientWithOpts(dockerclient.WithHost("https://builder.fly.dev"), dockerclient.WithDialContext(func(context.Context, string, string) (net.Conn, error) {
		return nil, io.EOF
	}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = docker.Close() })
	dial := dockerBuildkitDialer(ctx, docker, "private-app", nil)
	completed := make(chan struct{})
	var once sync.Once
	buildkit, err := client.New(buildkitTracingContext(ctx), "", client.WithContextDialer(func(ctx context.Context, address string) (net.Conn, error) {
		conn, err := dial(ctx, address)
		once.Do(func() { close(completed) })

		return conn, err
	}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = buildkit.Close() })
	select {
	case <-completed:
	case <-time.After(5 * time.Second):
		t.Fatal("BuildKit did not complete its first upgrade attempt")
	}
	found := false
	for _, span := range recorder.Ended() {
		if span.Name() != "docker_buildkit_upgrade" {
			continue
		}
		found = true
		attrs := dockerDiagnosticAttributes(span)
		require.Equal(t, parent.SpanContext().SpanID(), span.Parent().SpanID())
		require.Equal(t, parent.SpanContext().SpanID().String(), attrs["builder.attempt.id"])
		require.Equal(t, "connection_eof", attrs["builder.error.code"])
		require.Equal(t, "3", attrs["builder.upgrade.attempts"])
	}
	require.True(t, found)
}

// Ensure typed and pinned transport causes are useful without accepting arbitrary
// text, exporting private endpoints, or borrowing a cause from a joined error.
func TestDockerBuildErrorDiagnosticBoundaries(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{
		{fmt.Errorf("wrapped: %w", io.EOF), "connection_eof"},
		{status.Error(codes.Unavailable, "error reading from server: EOF"), "connection_eof"},
		{fmt.Errorf("failed to receive status: %w", status.Error(codes.Unavailable, "error reading from server: EOF")), "connection_eof"},
		{status.Error(codes.Canceled, "grpc: the client connection is closing"), "connection_closing"},
		{status.Error(codes.Canceled, "private-token"), "rpc_canceled"},
		{status.Error(codes.Unavailable, "error reading from server: read tcp private-address: read: operation timed out"), "network_timeout"},
		{status.Error(codes.Unavailable, "error reading from server: read tcp private-address: read: can't assign requested address"), "local_address_unavailable"},
		{status.Error(codes.Unavailable, "connection error: desc = \"transport: authentication handshake failed: tls: failed to verify certificate: x509: certificate signed by unknown authority\""), "tls_unknown_authority"},
		{&net.OpError{Op: "read", Err: syscall.EADDRNOTAVAIL}, "local_address_unavailable"},
		{x509.UnknownAuthorityError{}, "tls_unknown_authority"},
		{fmt.Errorf("nested: %w", errors.Join(io.EOF, errors.New("private-token"))), "unknown"},
		{errors.New("private-token: unable to upgrade to h2c, received 403"), "unknown"},
		{errors.New("unable to upgrade to h2c, received 403 private-token"), "unknown"},
		{status.Error(codes.Unavailable, "private-token"), "rpc_unavailable"},
	} {
		code, httpStatus := dockerBuildErrorCode(tc.err)
		require.Equal(t, tc.code, code)
		require.Zero(t, httpStatus)
	}
}

func dockerDiagnosticRecorder(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previous); _ = provider.Shutdown(context.Background()) })

	return recorder
}

func dockerDiagnosticAttributes(span sdktrace.ReadOnlySpan) map[string]string {
	attrs := make(map[string]string)
	for _, attr := range span.Attributes() {
		attrs[string(attr.Key)] = attr.Value.Emit()
	}
	return attrs
}
