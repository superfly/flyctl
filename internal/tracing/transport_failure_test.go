package tracing

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"syscall"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"golang.org/x/net/http2"
)

// Ensure protocol and socket errors stay on the failing HTTP attempt,
// and a normal end of body never becomes a transport failure.
func TestHTTPFailureBoundary(t *testing.T) {
	reset := &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
	for _, tc := range []struct {
		name, kind, phase string
		status            int
		err               error
	}{
		{"before headers", "reset", "round_trip", 0, reset},
		{"truncated body", "unexpected_eof", "response_body", 200, io.ErrUnexpectedEOF},
		{"HTTP2 stream", "http2_stream", "round_trip", 0, http2.StreamError{StreamID: 1, Code: http2.ErrCodeInternal}},
		{"bundled HTTP2", "http2_stream", "round_trip", 0, errors.New("stream error: stream ID 13; INTERNAL_ERROR; received from peer")},
		{"untrusted text", "error", "round_trip", 0, errors.New("proxy: stream error: stream ID 13; INTERNAL_ERROR; received from peer")},
		{"rate limited", "", "", 429, io.EOF},
		{"normal", "", "", 200, io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := tracetest.NewSpanRecorder()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
			defer tp.Shutdown(context.Background())
			ctx, span := tp.Tracer("test").Start(t.Context(), "request")
			req, err := http.NewRequestWithContext(ctx, "GET", "https://example.test", nil)
			if err != nil {
				t.Fatal(err)
			}
			transport := NewTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
				if tc.status == 0 {
					return nil, tc.err
				}
				body := io.NopCloser(readFunc(func(b []byte) (int, error) { return copy(b, "abc"), tc.err }))

				return &http.Response{StatusCode: tc.status, Header: http.Header{"Retry-After": {"12"}}, Body: body}, nil
			}))
			resp, err := transport.RoundTrip(req)
			if resp != nil {
				var n int
				n, err = resp.Body.Read(make([]byte, 10))
				resp.Body.Close()
				if n != 3 {
					t.Fatalf("read %d", n)
				}
			}
			if !errors.Is(err, tc.err) {
				t.Fatalf("lost original error %v", err)
			}
			span.End()
			set := attribute.NewSet(rec.Ended()[0].Attributes()...)
			for key, want := range map[attribute.Key]string{"http.client.failure.kind": tc.kind, "http.client.failure.phase": tc.phase} {
				got, present := set.Value(key)
				if present != (want != "") || got.AsString() != want {
					t.Fatalf("%s = %v, want %s", key, got, want)
				}
			}
			for key, want := range map[attribute.Key]struct {
				value   int64
				present bool
			}{
				"http.client.body_bytes_read":     {3, tc.phase == "response_body"},
				"http.client.retry_after_seconds": {12, tc.status == 429},
				"http.client.http2_error_code":    {2, tc.kind == "http2_stream"},
			} {
				v, present := set.Value(key)
				if present != want.present || present && v.AsInt64() != want.value {
					t.Fatalf("%s = %v", key, v)
				}
			}
		})
	}
}

// Ensure server failures can be followed into a separate API trace without
// exporting malformed headers or making the remote span the caller's parent.
func TestHTTPFailureLink(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	defer tp.Shutdown(context.Background())
	for _, tc := range []struct {
		status int
		id     string
	}{{500, "private text"}, {500, "aabbccddeeff00112233445566778899"}, {422, "aabbccddeeff00112233445566778899"}, {200, "aabbccddeeff00112233445566778899"}} {
		ctx, span := tp.Tracer("test").Start(t.Context(), "request")
		h := http.Header{}
		h.Set(HeaderFlyTraceId, tc.id)
		h.Set(HeaderFlySpanId, "1234567890abcdef")
		recordHTTPResponse(ctx, &http.Response{StatusCode: tc.status, Header: h})
		span.End()
	}
	s := rec.Ended()
	if len(s[0].Links()) != 0 || len(s[1].Links()) != 1 || len(s[2].Links()) != 1 || len(s[3].Links()) != 0 || s[1].Links()[0].SpanContext.SpanID().String() != "1234567890abcdef" || s[1].Parent().IsValid() {
		t.Fatal("unexpected server correlation")
	}
}
