package imgsrc

import (
	"context"
	"errors"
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

// Ensure BuildKit's actual gRPC span sees the canceled call context below the
// build wrapper, and a status returned to an active context has no local cause.
func TestBuildKitSolveCancellationTrace(t *testing.T) {
	for _, tt := range []struct {
		name, source, cause, caller, group string
		code                               codes.Code
	}{
		{"canceled context", "client_context", "status stream failed", "active", "active", codes.Canceled},
		{"canceled RPC", "rpc_status", "", "active", "active", codes.Canceled},
		{"caller timeout", "client_context", "context deadline exceeded", "deadline", "deadline", codes.Canceled},
		{"group failure", "client_context", "display failed", "active", "failure", codes.Canceled},
		{"success", "", "", "", "", codes.OK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			defer provider.Shutdown(context.Background())
			ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			ctx, parent := provider.Tracer("test").Start(ctx, "build")
			defer parent.End()
			caller, stopCaller := context.WithCancelCause(ctx)
			defer stopCaller(nil)
			group, stopGroup := context.WithCancelCause(caller)
			defer stopGroup(nil)
			solveCtx, cancel := context.WithCancelCause(withSolveContexts(group, caller))
			defer cancel(nil)

			server := grpc.NewServer()
			listener := bufconn.Listen(1024 * 1024)
			control.RegisterControlServer(server, buildkitSolveServer{solve: func() error {
				switch {
				case tt.caller == "deadline":
					stopCaller(context.DeadlineExceeded)
				case tt.group == "failure":
					stopGroup(errors.New(tt.cause))
				case tt.source == "client_context":
					cancel(errors.New(tt.cause))
				}

				return status.Error(tt.code, "context canceled")
			}})
			go func() { _ = server.Serve(listener) }()
			defer server.Stop()
			c, err := client.New(buildkitTracingContext(ctx), "tcp://builder.test:1234", client.WithContextDialer(
				func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) },
			))
			require.NoError(t, err)
			defer c.Close()

			_, err = c.ControlClient().Solve(solveCtx, &control.SolveRequest{})
			if tt.code == codes.OK {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.NoError(t, ctx.Err())
			spans := recorder.Ended()
			require.Len(t, spans, 1)
			span := spans[0]
			require.Equal(t, "moby.buildkit.v1.Control/Solve", span.Name())
			require.Equal(t, parent.SpanContext().SpanID(), span.Parent().SpanID())
			attrs := make(map[string]string)
			for _, attr := range span.Attributes() {
				attrs[string(attr.Key)] = attr.Value.Emit()
			}
			require.Equal(t, tt.caller, attrs["buildkit.solve.caller_context"])
			require.Equal(t, tt.group, attrs["buildkit.solve.group_context"])
			require.Equal(t, tt.source, attrs["buildkit.solve.cancellation_source"])
			require.Equal(t, tt.cause, attrs["context.cause"])
		})
	}
}

type buildkitSolveServer struct {
	control.UnimplementedControlServer
	solve func() error
}

func (s buildkitSolveServer) Solve(context.Context, *control.SolveRequest) (*control.SolveResponse, error) {
	return &control.SolveResponse{}, s.solve()
}
