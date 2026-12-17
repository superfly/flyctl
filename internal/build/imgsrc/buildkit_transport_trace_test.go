package imgsrc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	control "github.com/moby/buildkit/api/services/control"
	"github.com/moby/buildkit/client"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// Ensure only the failing Solve carries the bounded transport hint when the next attempt succeeds.
func TestBuildkitTransportAttemptTrace(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer provider.Shutdown(context.Background())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx, parent := provider.Tracer("test").Start(ctx, "build")
	defer parent.End()
	server := grpc.NewServer()
	listener := bufconn.Listen(1024 * 1024)
	replies := make(chan error, 2)
	replies <- status.Error(codes.Unavailable, "connection error: desc = \"transport: authentication handshake failed: read tcp private:443: read: connection reset by peer\"")
	replies <- nil
	control.RegisterControlServer(server, buildkitSolveServer{solve: func() error { return <-replies }})
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()
	c, err := client.New(buildkitTracingContext(ctx), "tcp://builder.test:1234", client.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	require.NoError(t, err)
	defer c.Close()
	_, err = c.ControlClient().Solve(ctx, &control.SolveRequest{})
	require.Equal(t, codes.Unavailable, status.Code(err))
	_, err = c.ControlClient().Solve(ctx, &control.SolveRequest{})
	require.NoError(t, err)
	spans := recorder.Ended()
	require.Len(t, spans, 2)
	for i, span := range spans {
		attrs := map[string]string{}
		for _, a := range span.Attributes() {
			attrs[string(a.Key)] = a.Value.Emit()
		}
		if i == 0 {
			require.Equal(t, "tls_handshake", attrs["buildkit.rpc.transport_stage"])
			require.Equal(t, "reset", attrs["buildkit.rpc.transport_reason"])
			require.Equal(t, "UNAVAILABLE", attrs["rpc.response.status_code"])
		} else {
			require.NotContains(t, attrs, "buildkit.rpc.transport_stage")
			require.NotContains(t, attrs, "buildkit.rpc.transport_reason")
		}
	}
}

// Ensure transport words inside an application failure cannot identify the RPC stage.
func TestBuildkitTransportHint(t *testing.T) {
	for _, tc := range []struct{ msg, stage, reason string }{
		{fmt.Sprintf("connection error: desc = %q", `transport: authentication handshake failed: tls: failed to verify certificate: x509: certificate signed by unknown authority (possibly because of "signature mismatch" while trying to verify candidate authority certificate "private")`), "tls_handshake", "unknown_authority"},
		{"grpc: the client connection is closing", "client_close", "closed"},
		{"error reading from server: EOF", "server_read", "eof"},
		{"error reading from server: unexpected EOF", "server_read", "eof"},
		{"closing transport due to: connection error: desc = \"error reading from server: EOF\", received prior goaway: private", "server_read", "eof"},
		{"error reading from server: read tcp private: wsarecv: A connection attempt failed because the connected party did not properly respond after a period of time, or established connection failed because connected host has failed to respond.", "server_read", "timeout"},
		{"connection error: desc = \"transport: Error while dialing: dial tcp private: connectex: No connection could be made because the target machine actively refused it.\"", "dial", "refused"},
		{"connection error: desc = \"transport: Error while dialing: dial tcp private:443: i/o timeout\"", "dial", "timeout"},
		{"connection error: desc = \"error reading server preface: EOF\"", "server_preface", "eof"},
		{"failed to solve: error reading from server: EOF", "", ""},
		{"unexpected EOF", "", ""},
	} {
		stage, reason := buildkitTransportHint(tc.msg)
		require.Equal(t, tc.stage, stage)
		require.Equal(t, tc.reason, reason)
	}
}

// Ensure an actual gRPC dial failure on ListWorkers is recorded before a Solve exists.
func TestBuildkitWorkerDialTrace(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer provider.Shutdown(context.Background())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx, parent := provider.Tracer("test").Start(ctx, "build")
	defer parent.End()
	c, err := client.New(buildkitTracingContext(ctx), "tcp://builder.test:1234", client.WithContextDialer(func(context.Context, string) (net.Conn, error) {
		return nil, errors.New("dial tcp private:443: connect: connection refused")
	}))
	require.NoError(t, err)
	defer c.Close()
	_, err = c.ControlClient().ListWorkers(ctx, &control.ListWorkersRequest{})
	require.Equal(t, codes.Unavailable, status.Code(err))
	spans := recorder.Ended()
	require.Len(t, spans, 1)
	attrs := map[string]string{}
	for _, a := range spans[0].Attributes() {
		attrs[string(a.Key)] = a.Value.Emit()
	}
	require.Equal(t, "dial", attrs["buildkit.rpc.transport_stage"])
	require.Equal(t, "refused", attrs["buildkit.rpc.transport_reason"])
}
