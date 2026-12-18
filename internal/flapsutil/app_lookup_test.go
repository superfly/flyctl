package flapsutil

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/flyerr"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"golang.org/x/net/http2"
)

type lookupRoundTrip func(*http.Request) (*http.Response, error)

func (f lookupRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Ensure traced recovery decisions agree with actual requests, even on a partial response.
func TestInitialAppLookup(t *testing.T) {
	t.Setenv("FLY_FLAPS_BASE_URL", "")
	timeout := &net.OpError{Op: "dial", Net: "tcp", Err: context.DeadlineExceeded}
	reset := http2.StreamError{StreamID: 1, Code: http2.ErrCodeInternal, Cause: errors.New("received from peer")}
	for _, tc := range []struct {
		name     string
		sequence []string
		cause    error
		status   int
	}{
		{"persistent", []string{"EOF", "EOF", "EOF", "EOF"}, io.EOF, 0},
		{"partial headers", []string{"partial", "EOF", "EOF"}, io.EOF, 0},
		{"unexpected EOF", []string{"unexpected", "unexpected", "unexpected"}, io.ErrUnexpectedEOF, 0},
		{"empty body", []string{"EOF", "EOF", "empty"}, io.EOF, 0},
		{"HTTP retry before EOF", []string{"503", "EOF", "EOF", "EOF"}, io.EOF, 0},
		{"dial timeout", []string{"timeout", "timeout", "timeout", "timeout"}, timeout, 0},
		{"cancel before recovery", []string{"EOF", "EOF", "cancel"}, context.Canceled, 0},
		{"deadline during recovery", []string{"EOF", "EOF", "EOF", "wait"}, context.DeadlineExceeded, 0},
		{"final status", []string{"EOF", "EOF", "EOF", "503"}, nil, 503},
		{"final timeout", []string{"EOF", "EOF", "EOF", "timeout"}, timeout, 0},
		{"final unexpected EOF", []string{"EOF", "EOF", "EOF", "unexpected"}, io.ErrUnexpectedEOF, 0},
		{"final body reset", []string{"EOF", "EOF", "EOF", "reset"}, reset, 0},
		{"final empty body", []string{"EOF", "EOF", "EOF", "empty"}, io.EOF, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				deadline := time.Now().Add(3 * time.Second)
				ctx, cancel := context.WithDeadline(t.Context(), deadline)
				defer cancel()
				ctx, span := sdktrace.NewTracerProvider().Tracer("test").Start(ctx, "lookup")
				defer span.End()
				calls := 0
				transport := lookupRoundTrip(func(r *http.Request) (*http.Response, error) {
					require.Equal(t, "GET", r.Method)
					require.Equal(t, "/v1/apps/example", r.URL.Path)
					require.Less(t, calls, len(tc.sequence))
					step := tc.sequence[calls]
					calls++
					switch step {
					case "EOF":
						return nil, io.EOF
					case "partial":
						httptrace.ContextClientTrace(r.Context()).GotFirstResponseByte()
						return nil, io.EOF
					case "reset":
						return &http.Response{Request: r, StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(iotest.ErrReader(reset))}, nil
					case "unexpected":
						return nil, io.ErrUnexpectedEOF
					case "timeout":
						return nil, timeout
					case "cancel":
						cancel()
						return nil, io.EOF
					case "wait":
						d, _ := r.Context().Deadline()
						require.Equal(t, deadline, d)
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
					status := map[string]int{"empty": 200, "503": 503}[step]
					require.NotZero(t, status)

					return &http.Response{Request: r, StatusCode: status, Header: make(http.Header), Body: http.NoBody}, nil
				})
				client, err := NewClientWithOptions(ctx, flaps.NewClientOpts{Tokens: tokens.Parse("test-token"), Transport: transport})
				require.NoError(t, err)
				_, err = GetInitialApp(NewContextWithClient(ctx, client), "example")
				require.Equal(t, len(tc.sequence), calls)
				events := span.(sdktrace.ReadOnlySpan).Events()
				require.NotEmpty(t, events)
				event := events[len(events)-1]
				require.Equal(t, "api.lookup.finished", event.Name)
				require.Contains(t, event.Attributes, attribute.Int("lookup.attempts", calls))
				switch tc.name {
				case "persistent":
					require.Contains(t, event.Attributes, attribute.String("lookup.eof_recovery", "attempted"))
					require.Contains(t, event.Attributes, attribute.Int("lookup.eligible_eofs", 4))
				case "partial headers":
					require.Contains(t, event.Attributes, attribute.String("lookup.eof_recovery", "partial_headers"))
				case "empty body":
					require.Contains(t, event.Attributes, attribute.String("lookup.eof_recovery", "response_received"))
				}
				if tc.status != 0 {
					var status *flaps.FlapsError
					require.ErrorAs(t, err, &status)
					require.Equal(t, tc.status, status.ResponseStatusCode)
				} else {
					require.ErrorIs(t, err, tc.cause)
				}
				if tc.name == "persistent" {
					var u *url.Error
					require.ErrorAs(t, err, &u)
					require.ErrorIs(t, u, io.EOF)
					require.Contains(t, flyerr.GetErrorSuggestion(err), "Retry the command")
				} else {
					require.Empty(t, flyerr.GetErrorSuggestion(err))
				}
			})
		})
	}
}
