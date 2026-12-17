package imgsrc

import (
	"context"
	"net/http/httptrace"
	"testing"
	"time"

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

// Ensure losing the first status stream and recovering on a new build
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
	require.Contains(t, events[0].Attributes, attribute.String("depot.attempt.result", "status_connection_lost"))
	require.Contains(t, events[0].Attributes, attribute.Bool("depot.attempt.retrying", true))
	require.Contains(t, events[1].Attributes, attribute.String("depot.attempt.result", "ok"))
	require.Contains(t, events[1].Attributes, attribute.Bool("depot.attempt.retrying", false))
}
