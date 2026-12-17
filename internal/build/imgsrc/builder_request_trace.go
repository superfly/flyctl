package imgsrc

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http/httptrace"
	"sync"
	"time"

	"github.com/moby/buildkit/util/grpcerrors"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
)

// A Docker operation can issue several HTTP requests (including a ping).
// Count observed milestones across that operation. A custom tunnel dialer
// can omit connection hooks, and a serialized request may never reach the peer.
func observeBuilderHTTP(ctx context.Context, span trace.Span) (context.Context, func(error)) {
	if !span.IsRecording() {
		return ctx, func(error) {}
	}
	var mu sync.Mutex
	var connections, reused, writes, writeErrors, firstBytes int
	start := time.Now()
	hooks := &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			mu.Lock()
			defer mu.Unlock()
			connections++
			if info.Reused {
				reused++
			}
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			mu.Lock()
			defer mu.Unlock()
			writes++
			if info.Err != nil {
				writeErrors++
			}
		},
		GotFirstResponseByte: func() {
			mu.Lock()
			defer mu.Unlock()
			firstBytes++
		},
	}

	return httptrace.WithClientTrace(ctx, hooks), func(err error) {
		mu.Lock()
		defer mu.Unlock()
		span.SetAttributes(attribute.Int("builder.http.connections", connections),
			attribute.Int("builder.http.reused", reused),
			attribute.Int("builder.http.write_callbacks", writes),
			attribute.Int("builder.http.write_errors", writeErrors),
			attribute.Int("builder.http.first_bytes", firstBytes),
			attribute.Int64("builder.http.elapsed_ms", time.Since(start).Milliseconds()),
			attribute.String("builder.http.result", builderRequestResult(err)))
		if deadline, ok := ctx.Deadline(); ok {
			span.SetAttributes(attribute.Int64("builder.http.budget_ms", max(0, deadline.Sub(start).Milliseconds())))
		}
	}
}

func builderRequestResult(err error) string {
	var network net.Error
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, net.ErrClosed):
		return "closed"
	case errors.As(err, &network) && network.Timeout():
		return "timeout"
	case network != nil:
		return "network"
	default:
		return "other"
	}
}

// Report what the retry loop decided on the owning build, independent of
// the worker's child spans and the final result of the command.
func recordDepotAttempt(ctx context.Context, number int, err error, retryable, retrying bool) {
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return
	}
	result := builderRequestResult(err)
	if err != nil {
		if st, ok := grpcerrors.AsGRPCStatus(err); ok && st.Code() == codes.Unavailable && isDepotStatusConnectionLoss(st.Message()) {
			result = "status_connection_lost"
		}
	}
	span.AddEvent("depot.attempt.finished", trace.WithAttributes(
		attribute.Int("depot.attempt.number", number),
		attribute.String("depot.attempt.result", result),
		attribute.Bool("depot.attempt.retryable", retryable),
		attribute.Bool("depot.attempt.retrying", retrying),
	))
}
