package imgsrc

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http/httptrace"
	"strings"
	"sync"
	"time"

	dockerclient "github.com/docker/docker/client"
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
		result := builderRequestResult(err)
		// The Info decoder drops the error chain. Use the request's own
		// cancellation signal only for a failed response read.
		if result == "response_read" && ctx.Err() != nil {
			result = builderRequestResult(ctx.Err())
		}
		span.SetAttributes(attribute.Int("builder.http.connections", connections),
			attribute.Int("builder.http.reused", reused),
			attribute.Int("builder.http.write_callbacks", writes),
			attribute.Int("builder.http.write_errors", writeErrors),
			attribute.Int("builder.http.first_bytes", firstBytes),
			attribute.Int64("builder.http.elapsed_ms", time.Since(start).Milliseconds()),
			attribute.String("builder.http.result", result))
		if deadline, ok := ctx.Deadline(); ok {
			span.SetAttributes(attribute.Int64("builder.http.budget_ms", max(0, deadline.Sub(start).Milliseconds())))
		}
	}
}

func builderRequestResult(err error) string {
	var network net.Error
	var op *net.OpError
	var dns *net.DNSError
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
	case dockerclient.IsErrConnectionFailed(err):
		// Docker can replace a refused dial with an opaque daemon error.
		return "connection_failed"
	case errors.As(err, &op), errors.As(err, &dns):
		// url.Error also implements net.Error for non-network failures.
		return "network"
	case strings.HasPrefix(err.Error(), "Error reading remote info: "):
		// Docker Info formats the decoder error with %v, dropping its type.
		return "response_read"
	default:
		return "other"
	}
}

func depotAttemptResult(err error) string {
	if err == nil {
		return "ok"
	}
	if errors.Is(err, errDepotWorkerDeadline) {
		return "deadline"
	}
	// A closing client connection can carry Canceled. Both Solve and
	// Status can report this loss, so the status alone cannot name the RPC.
	if isDepotConnectionLoss(err) {
		return "connection_lost"
	}
	if st, ok := grpcerrors.AsGRPCStatus(err); ok {
		switch st.Code() {
		case codes.Canceled:
			return "canceled"
		case codes.DeadlineExceeded:
			return "deadline"
		}
	}

	return builderRequestResult(err)
}

// Report what the retry loop decided on the owning build, independent of
// the worker's child spans and the final result of the command.
func recordDepotAttempt(ctx context.Context, number int, stage string, err error, retryable, retrying bool) {
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return
	}
	dnsResult := "none"
	var dns *net.DNSError
	if errors.As(err, &dns) && dns != nil {
		switch {
		case dns.IsTimeout:
			dnsResult = "timeout"
		case dns.IsNotFound:
			dnsResult = "not_found"
		default:
			dnsResult = "other"
		}
	}
	span.AddEvent("depot.attempt.finished", trace.WithAttributes(
		attribute.String("depot.attempt.connection_stage", stage),
		attribute.String("depot.attempt.dns_error", dnsResult),
		attribute.Int("depot.attempt.number", number),
		attribute.String("depot.attempt.result", depotAttemptResult(err)),
		attribute.Bool("depot.attempt.retryable", retryable),
		attribute.Bool("depot.attempt.retrying", retrying),
	))
}
