package imgsrc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	control "github.com/moby/buildkit/api/services/control"
	"github.com/moby/buildkit/client"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/uiex"
	"go.opentelemetry.io/otel"
	otelcodes "go.opentelemetry.io/otel/codes"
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

type probedDepotWorker struct {
	namedDepotWorker
	reply func() error
}

func (w *probedDepotWorker) ListWorkers(ctx context.Context, req *control.ListWorkersRequest) (*control.ListWorkersResponse, error) {
	if err := w.reply(); err != nil {
		return nil, err
	}

	return w.namedDepotWorker.ListWorkers(ctx, req)
}

// failuresOnlyRecorder also notes which spans are only exported if they fail.
type failuresOnlyRecorder struct {
	*tracetest.SpanRecorder
	failuresOnly map[string]bool
}

func (r failuresOnlyRecorder) OnStart(ctx context.Context, span sdktrace.ReadWriteSpan) {
	r.failuresOnly[span.SpanContext().SpanID().String()] = tracing.FailuresOnly(ctx)
	r.SpanRecorder.OnStart(ctx, span)
}

// Ensure TLS EOFs from a worker that is still starting don't mark the retried
// probes as failed, and that a worker that never starts still fails its connection span.
// Only the probes may be left out of the export when they don't fail.
func TestDepotReadinessProbeTrace(t *testing.T) {
	const handshake = `connection error: desc = "transport: authentication handshake failed: %s"`
	eof := status.Error(codes.Unavailable, fmt.Sprintf(handshake, "EOF"))
	unexpectedEOF := status.Error(codes.Unavailable, fmt.Sprintf(handshake, "unexpected EOF"))
	reset := status.Error(codes.Unavailable, fmt.Sprintf(handshake, "read tcp private:443: read: connection reset by peer"))

	for _, tc := range []struct {
		name       string
		failure    error
		failures   int
		probes     int
		probeCode  otelcodes.Code
		reason     string
		parentCode otelcodes.Code
	}{
		{"worker still starting", eof, 2, 3, otelcodes.Unset, "eof", otelcodes.Unset},
		{"worker never starts", eof, depotTLSHandshakeEOFLimit, depotTLSHandshakeEOFLimit, otelcodes.Unset, "eof", otelcodes.Error},
		{"interrupted handshake", unexpectedEOF, 1, 2, otelcodes.Error, "eof", otelcodes.Unset},
		{"other handshake failure", reset, 1, 2, otelcodes.Error, "reset", otelcodes.Unset},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := failuresOnlyRecorder{tracetest.NewSpanRecorder(), map[string]bool{}}
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			previous := otel.GetTracerProvider()
			otel.SetTracerProvider(provider)
			t.Cleanup(func() {
				otel.SetTracerProvider(previous)
				require.NoError(t, provider.Shutdown(context.Background()))
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			server := grpc.NewServer()
			listener := bufconn.Listen(1024 * 1024)
			calls := 0
			control.RegisterControlServer(server, &probedDepotWorker{reply: func() error {
				calls++
				if calls <= tc.failures {
					return tc.failure
				}

				return nil
			}})
			go func() { _ = server.Serve(listener) }()
			defer server.Stop()

			var c *client.Client
			defer func() {
				if c != nil {
					_ = c.Close()
				}
			}()
			_, _, err := new(depotWorker).connectDepotSDKWithRetry(ctx, func(ctx context.Context) (*client.Client, error) {
				if c != nil {
					return c, nil
				}
				var err error
				c, err = client.New(buildkitTracingContext(ctx), "tcp://builder.test:1234", client.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))

				return c, err
			}, &uiex.BuilderMeta{}, time.Millisecond)
			if tc.parentCode == otelcodes.Error {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			spans := recorder.Ended()
			require.Len(t, spans, tc.probes+1)
			parent := spans[tc.probes]
			require.Equal(t, "depot.connect_worker", parent.Name())
			require.Equal(t, tc.parentCode, parent.Status().Code)
			require.False(t, recorder.failuresOnly[parent.SpanContext().SpanID().String()])
			for i, span := range spans[:tc.probes] {
				require.Equal(t, "moby.buildkit.v1.Control/ListWorkers", span.Name())
				require.True(t, recorder.failuresOnly[span.SpanContext().SpanID().String()])
				attrs := map[string]string{}
				for _, a := range span.Attributes() {
					attrs[string(a.Key)] = a.Value.Emit()
				}
				if i >= tc.failures {
					require.Equal(t, otelcodes.Unset, span.Status().Code)
					require.NotContains(t, attrs, "buildkit.rpc.transport_stage")

					continue
				}
				require.Equal(t, tc.probeCode, span.Status().Code)
				require.Equal(t, "tls_handshake", attrs["buildkit.rpc.transport_stage"])
				require.Equal(t, tc.reason, attrs["buildkit.rpc.transport_reason"])
				require.Equal(t, "UNAVAILABLE", attrs["rpc.response.status_code"])
			}
		})
	}
}

// Ensure the same TLS EOF still fails a ListWorkers call that isn't a readiness probe.
func TestBuildkitTLSHandshakeEOFTrace(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer provider.Shutdown(context.Background())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx, parent := provider.Tracer("test").Start(ctx, "build")
	defer parent.End()
	server := grpc.NewServer()
	listener := bufconn.Listen(1024 * 1024)
	control.RegisterControlServer(server, &probedDepotWorker{reply: func() error {
		return status.Error(codes.Unavailable, `connection error: desc = "transport: authentication handshake failed: EOF"`)
	}})
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()
	c, err := client.New(buildkitTracingContext(ctx), "tcp://builder.test:1234", client.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	require.NoError(t, err)
	defer c.Close()
	_, err = workerHostname(ctx, c)
	require.Error(t, err)
	spans := recorder.Ended()
	require.Len(t, spans, 1)
	require.Equal(t, "moby.buildkit.v1.Control/ListWorkers", spans[0].Name())
	require.Equal(t, otelcodes.Error, spans[0].Status().Code)
}

// buildkitSessionServer keeps a Session open until the client closes it, unless
// it has an error to return.
type buildkitSessionServer struct {
	buildkitSolveServer
	err error
}

func (s buildkitSessionServer) Session(stream control.Control_SessionServer) error {
	if s.err != nil {
		return s.err
	}
	for {
		if _, err := stream.Recv(); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
	}
}

// Ensure a write after flyctl closes the Session stream doesn't mark the span as
// failed, and that other errors still do.
func TestBuildkitSessionCloseTrace(t *testing.T) {
	closed := status.Error(codes.Internal, sentAfterClose)

	for _, tc := range []struct {
		name       string
		server     buildkitSessionServer
		call       func(context.Context, control.ControlClient) error
		span       string
		spanStatus otelcodes.Code
	}{
		{"write after close", buildkitSessionServer{}, func(ctx context.Context, c control.ControlClient) error {
			stream, err := c.Session(ctx)
			if err != nil {
				return err
			}
			if err := stream.CloseSend(); err != nil {
				return err
			}

			return stream.Send(&control.BytesMessage{})
		}, "Session", otelcodes.Unset},
		{"session error", buildkitSessionServer{err: status.Error(codes.Internal, "session failed")}, func(ctx context.Context, c control.ControlClient) error {
			stream, err := c.Session(ctx)
			if err != nil {
				return err
			}
			_, err = stream.Recv()

			return err
		}, "Session", otelcodes.Error},
		{"same message from solve", buildkitSessionServer{buildkitSolveServer: buildkitSolveServer{solve: func() error { return closed }}}, func(ctx context.Context, c control.ControlClient) error {
			_, err := c.Solve(ctx, &control.SolveRequest{})

			return err
		}, "Solve", otelcodes.Error},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			defer provider.Shutdown(context.Background())
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ctx, parent := provider.Tracer("test").Start(ctx, "build")
			defer parent.End()
			server := grpc.NewServer()
			listener := bufconn.Listen(1024 * 1024)
			control.RegisterControlServer(server, tc.server)
			go func() { _ = server.Serve(listener) }()
			defer server.Stop()
			c, err := client.New(buildkitTracingContext(ctx), "tcp://builder.test:1234", client.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
			require.NoError(t, err)
			defer c.Close()

			require.Equal(t, codes.Internal, status.Code(tc.call(ctx, c.ControlClient())))

			spans := recorder.Ended()
			require.Len(t, spans, 1)
			require.Equal(t, "moby.buildkit.v1.Control/"+tc.span, spans[0].Name())
			require.Equal(t, tc.spanStatus, spans[0].Status().Code)
			attrs := map[string]string{}
			for _, a := range spans[0].Attributes() {
				attrs[string(a.Key)] = a.Value.Emit()
			}
			require.Equal(t, "INTERNAL", attrs["rpc.response.status_code"])
		})
	}
}
