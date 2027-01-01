package flapsutil

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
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

// Two ten-minute GETs exhaust fly-go's elapsed budget before its third attempt.
func TestInitialAppLookupElapsedBudget(t *testing.T) {
	t.Setenv("FLY_FLAPS_BASE_URL", "")
	for _, outcome := range []string{"success", "persistent EOF", "redirect", "partial headers"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				transport := lookupRoundTrip(func(r *http.Request) (*http.Response, error) {
					require.Equal(t, http.MethodGet, r.Method)
					require.Equal(t, "/v1/apps/example", r.URL.Path)
					calls++
					if calls <= 2 {
						time.Sleep(10 * time.Minute)
						if calls == 1 && outcome == "partial headers" {
							httptrace.ContextClientTrace(r.Context()).GotFirstResponseByte()
						}
						return nil, io.EOF
					}

					require.Equal(t, 3, calls)
					deadline, ok := r.Context().Deadline()
					require.True(t, ok)
					require.Equal(t, 5*time.Second, time.Until(deadline))
					switch outcome {
					case "success":
						body := io.NopCloser(strings.NewReader(`{"name":"example"}`))
						return &http.Response{Request: r, StatusCode: http.StatusOK, Body: body}, nil
					case "redirect":
						header := http.Header{"Location": {"/v1/apps/example"}}
						return &http.Response{Request: r, StatusCode: http.StatusTemporaryRedirect, Header: header, Body: http.NoBody}, nil
					default:
						return nil, io.EOF
					}
				})
				ctx := t.Context()
				client, err := NewClientWithOptions(ctx, flaps.NewClientOpts{Tokens: tokens.Parse("test-token"), Transport: transport})
				require.NoError(t, err)
				app, err := GetInitialApp(NewContextWithClient(ctx, client), "example")
				if outcome == "partial headers" {
					require.Equal(t, 2, calls)
					require.ErrorIs(t, err, io.EOF)
					require.Empty(t, flyerr.GetErrorSuggestion(err))
					return
				}
				require.Equal(t, 3, calls)
				switch outcome {
				case "success":
					require.NoError(t, err)
					require.Equal(t, "example", app.Name)
				case "persistent EOF":
					require.ErrorIs(t, err, io.EOF)
					require.Contains(t, flyerr.GetErrorSuggestion(err), "Retry the command")
				case "redirect":
					require.ErrorContains(t, err, "app lookup retry limit reached")
				}
			})
		})
	}
}

func TestInitialAppLookupHTTPSProxy(t *testing.T) {
	t.Setenv("FLY_FLAPS_BASE_URL", "https://example.invalid")
	var tunnels atomic.Int32
	proxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "example.invalid:443" {
			t.Errorf("unexpected proxy request: %s %s", r.Method, r.Host)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if tunnels.Add(1) == 4 {
			// The fresh connection must still use the proxy and honor its refusal.
			w.WriteHeader(http.StatusProxyAuthRequired)
			return
		}
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		// Finish CONNECT, then close during the origin's TLS handshake.
		if _, err := io.WriteString(conn, "HTTP/1.1 200 OK\r\n\r\n"); err != nil {
			t.Error(err)
			return
		}
		if _, err := rw.ReadByte(); err != nil {
			t.Error(err)
		}
	}))
	defer proxy.Close()

	u, err := url.Parse(proxy.URL)
	require.NoError(t, err)
	tr := proxy.Client().Transport.(*http.Transport)
	tr.Proxy = http.ProxyURL(u)
	client, err := NewClientWithOptions(t.Context(), flaps.NewClientOpts{Tokens: tokens.Parse("test-token"), Transport: tr})
	require.NoError(t, err)
	_, err = GetInitialApp(NewContextWithClient(t.Context(), client), "example")
	require.EqualValues(t, 4, tunnels.Load())
	require.ErrorContains(t, err, http.StatusText(http.StatusProxyAuthRequired))
}

// Ensure a recovery read uses a fresh HTTP/2 connection and leaves the normal pool intact.
func TestIsolatedMachineRead(t *testing.T) {
	addresses := make(chan string, 3)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addresses <- r.RemoteAddr
		w.WriteHeader(http.StatusOK)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	t.Setenv("FLY_FLAPS_BASE_URL", server.URL)
	c, err := NewClientWithOptions(t.Context(), flaps.NewClientOpts{Transport: server.Client().Transport, Tokens: &tokens.Tokens{}})
	require.NoError(t, err)
	for _, ctx := range []context.Context{t.Context(), WithFreshRead(t.Context()), t.Context()} {
		require.NoError(t, c.Wait(ctx, "app", "id", flaps.WithWaitStates("started")))
	}
	first, second, third := <-addresses, <-addresses, <-addresses
	require.NotEqual(t, first, second)
	require.Equal(t, first, third)
}
