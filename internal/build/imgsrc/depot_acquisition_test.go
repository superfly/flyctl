package imgsrc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	cliv1 "github.com/depot/depot-go/proto/depot/cli/v1"
	"github.com/depot/depot-go/proto/depot/cli/v1/cliv1connect"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

type depotAcquisitionClient struct {
	cliv1connect.BuildServiceClient
	get func(context.Context, *connect.Request[cliv1.GetBuildKitConnectionRequest]) (*connect.Response[cliv1.GetBuildKitConnectionResponse], error)
}

func (c depotAcquisitionClient) GetBuildKitConnection(ctx context.Context, req *connect.Request[cliv1.GetBuildKitConnectionRequest]) (*connect.Response[cliv1.GetBuildKitConnectionResponse], error) {
	return c.get(ctx, req)
}

// Ensure acquisition diagnostics distinguish pending waits from stalled RPCs,
// preserve cancellation and successful recovery, and exclude worker credentials.
func TestDepotAcquisitionDiagnostics(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		require.NoError(t, provider.Shutdown(context.Background()))
	})
	for _, tc := range []struct {
		name, phase, outcome    string
		calls, pending          int64
		rpcMs, waitMs, lastWait int64
	}{
		{"active", "active", "success", 1, 0, 0, 0, 0},
		{"pending then active", "active", "success", 2, 1, 0, 1000, 1000},
		{"pending deadline", "pending", "deadline_exceeded", 1, 1, 0, 5000, 10000},
		{"RPC deadline", "rpc", "deadline_exceeded", 1, 0, 5000, 0, 0},
		{"pending then RPC deadline", "rpc", "deadline_exceeded", 2, 1, 4000, 1000, 1000},
		{"RPC error", "rpc", "error", 1, 0, 0, 0, 0},
		{"server deadline", "rpc", "error", 1, 0, 0, 0, 0},
		{"transport deadline before provisioning deadline", "rpc", "deadline_exceeded", 1, 0, 0, 0, 0},
		{"dial deadline before provisioning deadline", "rpc", "deadline_exceeded", 1, 0, 0, 0, 0},
		{"empty response", "response", "error", 1, 0, 0, 0, 0},
		{"canceled pending", "pending", "canceled", 1, 1, 0, 0, 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				recorder.Reset()
				ctx, parent := provider.Tracer("test").Start(context.Background(), "depot_build")
				ctx, cancel := context.WithTimeoutCause(ctx, 5*time.Second, fmt.Errorf("provisioning Depot builder: %w", context.DeadlineExceeded))
				defer cancel()
				var calls int64
				client := depotAcquisitionClient{get: func(ctx context.Context, req *connect.Request[cliv1.GetBuildKitConnectionRequest]) (*connect.Response[cliv1.GetBuildKitConnectionResponse], error) {
					require.Equal(t, "test-build", req.Msg.BuildId)
					calls++
					switch {
					case tc.name == "RPC error":
						return nil, connect.NewError(connect.CodeUnavailable, errors.New("unavailable"))
					case tc.name == "server deadline":
						return nil, connect.NewError(connect.CodeDeadlineExceeded, errors.New("server deadline"))
					case tc.name == "transport deadline before provisioning deadline":
						return nil, connect.NewError(connect.CodeDeadlineExceeded, context.DeadlineExceeded)
					case tc.name == "dial deadline before provisioning deadline":
						return nil, connect.NewError(connect.CodeDeadlineExceeded, os.ErrDeadlineExceeded)
					case tc.name == "RPC deadline" || tc.name == "pending then RPC deadline" && calls == 2:
						<-ctx.Done()
						return nil, ctx.Err()
					case tc.name == "empty response":
						return connect.NewResponse(&cliv1.GetBuildKitConnectionResponse{}), nil
					case tc.pending > 0 && calls == 1:
						if tc.name == "canceled pending" {
							cancel()
						}
						return connect.NewResponse(&cliv1.GetBuildKitConnectionResponse{Connection: &cliv1.GetBuildKitConnectionResponse_Pending{
							Pending: &cliv1.GetBuildKitConnectionResponse_PendingConnection{WaitMs: int32(tc.lastWait)},
						}}), nil
					default:
						return connect.NewResponse(activeConnection("tcp://worker.test", "worker.test", "secret-cert", "secret-key")), nil
					}
				}}
				worker, err := waitForDepotWorker(ctx, client, "test-build", "secret-token")
				parent.End()
				if tc.outcome == "success" {
					require.NoError(t, err)
					require.Equal(t, "tcp://worker.test", worker.GetEndpoint())
				} else {
					require.Error(t, err)
					require.Nil(t, worker)
					if ctx.Err() != nil {
						require.ErrorIs(t, err, ctx.Err())
					}
				}
				require.Equal(t, tc.outcome == "deadline_exceeded", errors.Is(err, errDepotWorkerDeadline))
				require.Equal(t, tc.calls, calls)
				spans := recorder.Ended()
				require.Len(t, spans, 2)
				span := spans[0]
				require.Equal(t, "depot.acquire_worker", span.Name())
				require.Equal(t, parent.SpanContext().SpanID(), span.Parent().SpanID())
				for _, want := range []attribute.KeyValue{
					attribute.String("depot.build.id", "test-build"),
					attribute.String("depot.acquire.phase", tc.phase),
					attribute.String("depot.acquire.outcome", tc.outcome),
					attribute.Int64("depot.acquire.budget_ms", 5000),
					attribute.Int64("depot.acquire.rpc_calls", tc.calls),
					attribute.Int64("depot.acquire.pending_responses", tc.pending),
					attribute.Int64("depot.acquire.rpc_duration_ms", tc.rpcMs),
					attribute.Int64("depot.acquire.pending_duration_ms", tc.waitMs),
					attribute.Int64("depot.acquire.last_wait_ms", tc.lastWait),
				} {
					require.Contains(t, span.Attributes(), want)
				}
				if tc.name == "server deadline" {
					require.Contains(t, span.Attributes(), attribute.String("depot.acquire.rpc_code", "deadline_exceeded"))
				}
				if err == nil {
					require.Equal(t, codes.Unset, span.Status().Code)
					require.Empty(t, span.Events())
				} else {
					require.Equal(t, codes.Error, span.Status().Code)
				}
				for _, secret := range []string{"secret-token", "secret-cert", "secret-key", "worker.test"} {
					require.NotContains(t, fmt.Sprint(span.Attributes(), span.Events()), secret)
				}
			})
		})
	}
}
