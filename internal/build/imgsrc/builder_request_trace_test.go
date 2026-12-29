package imgsrc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	dockerclient "github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/iostreams"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Ensure a completed ping and a stalled Docker request remain distinct
// in the aggregate even when a detached callback arrives after return.
func TestBuilderRequestMilestones(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	defer provider.Shutdown(context.Background())
	ctx, span := provider.Tracer("test").Start(t.Context(), "docker.info")
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ctx, finish := observeBuilderHTTP(ctx, span)
	h := httptrace.ContextClientTrace(ctx)
	h.GotConn(httptrace.GotConnInfo{})
	h.WroteRequest(httptrace.WroteRequestInfo{})
	h.GotFirstResponseByte()
	h.GotConn(httptrace.GotConnInfo{Reused: true})
	h.WroteRequest(httptrace.WroteRequestInfo{})
	finish(context.DeadlineExceeded)
	h.GotFirstResponseByte()
	span.End()
	attrs := rec.Ended()[0].Attributes()
	require.Contains(t, attrs, attribute.Int("builder.http.write_callbacks", 2))
	require.Contains(t, attrs, attribute.Int("builder.http.first_bytes", 1))
	require.Contains(t, attrs, attribute.Int("builder.http.reused", 1))
	require.Contains(t, attrs, attribute.String("builder.http.result", "deadline"))
}

// Ensure losing the first connection and recovering on a new build
// leaves a retry decision and a distinct successful terminal result.
func TestDepotAttemptResults(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	defer provider.Shutdown(context.Background())
	ctx, span := provider.Tracer("test").Start(t.Context(), "depot_builder")
	streams, _, _, _ := iostreams.Test()
	count := 0
	_, err := depotBuildWithAttempt(ctx, streams, ImageOptions{}, "", newBuild(42, false), DepotBuilderScopeOrganization, time.Second, func(context.Context, *iostreams.IOStreams, ImageOptions, string, *build, depotBuilderScope, time.Duration) (*DeploymentImage, bool, error) {
		count++
		if count == 1 {
			return nil, true, status.Error(codes.Unavailable, "error reading from server: EOF")
		}

		return &DeploymentImage{}, false, nil
	})
	span.End()
	require.NoError(t, err)
	events := rec.Ended()[0].Events()
	require.Len(t, events, 2)
	require.Contains(t, events[0].Attributes, attribute.String("depot.attempt.result", "connection_lost"))
	require.Contains(t, events[0].Attributes, attribute.Bool("depot.attempt.retrying", true))
	require.Contains(t, events[1].Attributes, attribute.String("depot.attempt.result", "ok"))
	require.Contains(t, events[1].Attributes, attribute.Bool("depot.attempt.retrying", false))
}

// Ensure the same RPC disconnect on Solve and Status is attributable only
// to the connection, and a retryable closing connection is not a user cancel.
func TestDepotGRPCResults(t *testing.T) {
	loss := status.Error(codes.Unavailable, "error reading from server: EOF")
	for _, tc := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("failed to solve: %w", loss), "connection_lost"},
		{fmt.Errorf("failed to receive status: %w", loss), "connection_lost"},
		{status.Error(codes.Canceled, "grpc: the client connection is closing"), "connection_lost"},
		{status.Error(codes.Canceled, "context canceled"), "canceled"},
		{status.Error(codes.DeadlineExceeded, "deadline"), "deadline"},
		{fmt.Errorf("%w: %w", errDepotWorkerDeadline, errors.New("worker pending")), "deadline"},
		{status.Error(codes.Unavailable, "unrelated"), "other"},
	} {
		require.Equal(t, tc.want, depotAttemptResult(tc.err), tc.err.Error())
	}
}

// Ensure Docker's client wrappers and net/http's URL error preserve the
// distinction between a failed dial, a broken body and a protocol failure.
func TestBuilderClientErrors(t *testing.T) {
	for _, tc := range []struct {
		name            string
		cause           error
		heartbeat, info string
	}{
		{"refused", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, "network", "connection_failed"},
		// Docker wraps all remaining Do errors, including protocol errors.
		{"protocol", errors.New("unsupported protocol"), "other", "connection_failed"},
		{"truncated", nil, "ok", "response_read"},
		{"deadline", context.DeadlineExceeded, "deadline", "deadline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: builderTransport(func(req *http.Request) (*http.Response, error) {
				if tc.cause != nil {
					return nil, tc.cause
				}
				return &http.Response{Request: req, StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader("{"))}, nil
			})}
			docker, err := dockerclient.New(dockerclient.WithHost("tcp://builder.invalid:2375"), dockerclient.WithHTTPClient(client), dockerclient.WithAPIVersion("1.47"))
			require.NoError(t, err)
			defer docker.Close()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://builder.invalid/heartbeat", nil)
			require.NoError(t, err)
			resp, err := client.Do(req)
			if resp != nil {
				resp.Body.Close()
			}
			require.Equal(t, tc.heartbeat, builderRequestResult(err))
			_, err = docker.Info(t.Context(), dockerclient.InfoOptions{})
			require.Equal(t, tc.info, builderRequestResult(err))
		})
	}
}

// Ensure a stalled Docker Info body preserves cancellation and timeout
// even though the SDK returns a formatted decoder error without a cause.
func TestBuilderInfoBodyCancellation(t *testing.T) {
	for _, want := range []string{"deadline", "canceled"} {
		t.Run(want, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rec := tracetest.NewSpanRecorder()
				provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
				defer provider.Shutdown(context.Background())
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				ctx, span := provider.Tracer("test").Start(ctx, "docker.info")
				ctx, finish := observeBuilderHTTP(ctx, span)
				client := &http.Client{Transport: builderTransport(func(req *http.Request) (*http.Response, error) {
					reader, writer := io.Pipe()
					go func() {
						<-req.Context().Done()
						_ = writer.CloseWithError(req.Context().Err())
					}()
					if want == "canceled" {
						time.AfterFunc(time.Second, cancel)
					}

					return &http.Response{Request: req, StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: reader}, nil
				})}
				docker, err := dockerclient.New(dockerclient.WithHost("tcp://builder.invalid:2375"), dockerclient.WithHTTPClient(client), dockerclient.WithAPIVersion("1.47"))
				require.NoError(t, err)
				defer docker.Close()
				_, err = docker.Info(ctx, dockerclient.InfoOptions{})
				require.Error(t, err)
				finish(err)
				span.End()
				require.Contains(t, span.(sdktrace.ReadOnlySpan).Attributes(), attribute.String("builder.http.result", want))
			})
		})
	}
}

// Ensure the retry retains both failure stages without copying DNS names into the events.
func TestDepotAttemptSetupFailures(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	defer provider.Shutdown(context.Background())
	ctx, span := provider.Tracer("test").Start(t.Context(), "depot_builder")
	streams, _, _, _ := iostreams.Test()
	state := newBuild(42, false)
	calls := 0
	_, err := depotBuildWithAttempt(ctx, streams, ImageOptions{}, "", state, DepotBuilderScopeOrganization, time.Second, func(context.Context, *iostreams.IOStreams, ImageOptions, string, *build, depotBuilderScope, time.Duration) (*DeploymentImage, bool, error) {
		calls++
		if calls == 1 {
			state.BuilderMeta.DepotConnectionStage = "acquire"
			return nil, true, fmt.Errorf("wrapped: %w", &net.DNSError{Name: "sensitive.example", IsNotFound: true})
		}
		state.BuilderMeta.DepotConnectionStage = "ensure_builder"

		return nil, true, io.ErrUnexpectedEOF
	})
	span.End()
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	events := rec.Ended()[0].Events()
	require.Len(t, events, 2)
	require.Contains(t, events[0].Attributes, attribute.String("depot.attempt.connection_stage", "acquire"))
	require.Contains(t, events[0].Attributes, attribute.String("depot.attempt.dns_error", "not_found"))
	require.NotContains(t, fmt.Sprint(events), "sensitive.example")
	require.Contains(t, events[1].Attributes, attribute.String("depot.attempt.connection_stage", "ensure_builder"))
	require.Contains(t, events[1].Attributes, attribute.String("depot.attempt.dns_error", "none"))
}
