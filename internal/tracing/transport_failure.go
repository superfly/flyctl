package tracing

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/net/http2"
)

// Record only the surface where the failure was observed. In particular,
// RoundTrip can fail after a successful write and before headers arrive.
func recordHTTPFailure(ctx context.Context, phase string, err error) {
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return
	}
	kind, winsock := socketOutcome(err)
	var dns *net.DNSError
	var stream http2.StreamError
	switch {
	case errors.As(err, &dns):
		result, _ := dnsOutcome(dns)
		kind = "dns_" + result
	case errors.As(err, &stream):
		kind = "http2_stream"
		span.SetAttributes(attribute.Int64("http.client.http2_error_code", int64(stream.Code)))
	case peerInternalStreamError(err):
		kind = "http2_stream"
		span.SetAttributes(attribute.Int64("http.client.http2_error_code", int64(http2.ErrCodeInternal)))
	case errors.Is(err, io.ErrUnexpectedEOF):
		kind = "unexpected_eof"
	case errors.Is(err, io.EOF):
		kind = "eof"
	case errors.Is(err, syscall.ECONNRESET), winsock == 10054:
		kind = "reset"
	case errors.Is(err, syscall.EPIPE):
		kind = "broken_pipe"
	case errors.Is(err, net.ErrClosed):
		kind = "closed"
	}
	span.SetAttributes(attribute.String("http.client.failure.phase", phase), attribute.String("http.client.failure.kind", kind))
	if winsock != 0 {
		span.SetAttributes(attribute.Int("http.client.failure.winsock_error", winsock))
	}
	var op *net.OpError
	if errors.As(err, &op) {
		switch op.Op {
		case "dial", "read", "write":
			span.SetAttributes(attribute.String("http.client.failure.operation", op.Op))
		}
	}
}

// net/http's bundled HTTP/2 transport uses an unexported stream error.
// Accept only its exact peer INTERNAL_ERROR spelling and a valid stream ID.
func peerInternalStreamError(err error) bool {
	const prefix = "stream error: stream ID "
	const suffix = "; INTERNAL_ERROR; received from peer"
	text, ok := strings.CutPrefix(err.Error(), prefix)
	if !ok {
		return false
	}
	id, ok := strings.CutSuffix(text, suffix)
	if !ok {
		return false
	}
	n, err := strconv.ParseUint(id, 10, 31)

	return err == nil && n > 0
}

// Keep the actual header private, including malformed values from proxies.
func recordHTTPResponse(ctx context.Context, resp *http.Response) {
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return
	}
	if resp.StatusCode >= 400 && resp.StatusCode <= 599 {
		// The API can return a separate server trace. Link it without
		// changing the current parent or copying arbitrary response headers.
		remote := SpanContextFromHeaders(resp)
		span.SetAttributes(attribute.Bool("http.client.server_trace_available", remote.IsValid()))
		if remote.IsValid() && remote.TraceID() != span.SpanContext().TraceID() {
			span.AddLink(trace.Link{SpanContext: remote.WithRemote(true)})
		}
	}
	if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable {
		return
	}
	value := strings.TrimSpace(resp.Header.Get("Retry-After"))
	kind := "invalid"
	if value == "" {
		kind = "absent"
	} else if seconds, err := strconv.ParseUint(value, 10, 32); err == nil {
		kind = "seconds"
		span.SetAttributes(attribute.Int64("http.client.retry_after_seconds", int64(seconds)))
	} else if _, err := http.ParseTime(value); err == nil {
		kind = "date"
	}
	span.SetAttributes(attribute.String("http.client.retry_after_kind", kind))
}
