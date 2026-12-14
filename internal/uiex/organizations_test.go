package uiex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/config"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

type organizationTransport func(*http.Request) (*http.Response, error)

func (f organizationTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type organizationReadFunc func([]byte) (int, error)

func (f organizationReadFunc) Read(p []byte) (int, error) { return f(p) }

// Ensure organization HTTP spans retain the network error and any cancellation observed at failure time.
func TestGetOrganizationCancellationTracing(t *testing.T) {
	for _, tc := range []struct {
		name       string
		cause      error
		duringRead bool
		attempts   int
	}{
		{"ordinary EOF", nil, false, 2},
		{"canceled during request", fmt.Errorf("interrupted: %w", context.Canceled), false, 1},
		{"canceled during body read", context.Canceled, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			defer provider.Shutdown(context.Background())
			ctx := config.NewContext(context.Background(), &config.Config{Tokens: &tokens.Tokens{}})
			ctx, parent := provider.Tracer("test").Start(ctx, "lookup")
			defer parent.End()
			ctx, cancel := context.WithCancelCause(ctx)
			defer cancel(nil)

			transport := organizationTransport(func(req *http.Request) (*http.Response, error) {
				if tc.duringRead {
					body := organizationReadFunc(func([]byte) (int, error) {
						cancel(tc.cause)
						return 0, io.ErrUnexpectedEOF
					})

					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(body), Request: req}, nil
				}
				if tc.cause != nil {
					cancel(tc.cause)
				}

				return nil, io.EOF
			})
			client, err := NewWithOptions(ctx, NewClientOpts{Transport: transport})
			require.NoError(t, err)
			_, err = client.GetOrganization(ctx, "demo")
			wantErr := io.EOF
			if tc.duringRead {
				wantErr = io.ErrUnexpectedEOF
			}
			require.ErrorIs(t, err, wantErr)
			spans := recorder.Ended()
			require.Len(t, spans, tc.attempts)
			for _, span := range spans {
				require.Equal(t, wantErr.Error(), span.Status().Description)
				if tc.cause != nil {
					require.Contains(t, span.Attributes(), attribute.String("context.cause", tc.cause.Error()))
					require.Contains(t, span.Attributes(), attribute.String("context.cause.type", "canceled"))
				} else {
					attrs := attribute.NewSet(span.Attributes()...)
					require.False(t, attrs.HasValue("context.cause"))
					require.False(t, attrs.HasValue("context.cause.type"))
				}
			}
		})
	}
}

func TestGetOrganizationRetryBoundary(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		cancel   bool
		attempts int
	}{
		{"wrapped EOF", fmt.Errorf("transport: %w", io.EOF), false, 2},
		{"unexpected EOF", io.ErrUnexpectedEOF, false, 2},
		{"untyped EOF", errors.New("EOF"), false, 1},
		{"canceled during request", io.EOF, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, client := newLaunchChecksTestClient(t, nil)
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			attempts := 0
			client.httpClient.Transport = organizationTransport(func(req *http.Request) (*http.Response, error) {
				attempts++
				require.Equal(t, ctx, req.Context())
				if tc.cancel {
					cancel()
				}

				return nil, tc.err
			})
			_, err := client.GetOrganization(ctx, "demo")
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, tc.attempts, attempts)
		})
	}
}

func TestGetOrganizationRetriesOneGatewayFailure(t *testing.T) {
	ctx, client := newLaunchChecksTestClient(t, nil)
	attempts := 0
	client.httpClient.Transport = organizationTransport(func(req *http.Request) (*http.Response, error) {
		attempts++
		status := http.StatusGatewayTimeout
		body := `{}`
		if attempts == 2 {
			status = http.StatusOK
			body = `{"organization":{"slug":"demo"}}`
		}

		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})

	org, err := client.GetOrganization(ctx, "demo")
	require.NoError(t, err)
	require.Equal(t, "demo", org.Slug)
	require.Equal(t, 2, attempts)
}

func TestGetOrganizationStopsAfterTwoGatewayFailures(t *testing.T) {
	ctx, client := newLaunchChecksTestClient(t, nil)
	attempts := 0
	client.httpClient.Transport = organizationTransport(func(req *http.Request) (*http.Response, error) {
		attempts++

		return &http.Response{StatusCode: http.StatusGatewayTimeout, Body: io.NopCloser(strings.NewReader("gateway timeout")), Request: req}, nil
	})

	_, err := client.GetOrganization(ctx, "demo")
	require.ErrorContains(t, err, "status 504")
	require.Equal(t, 2, attempts)
}

// A slug is one path segment, so characters like / ? # and .. can't change
// which endpoint is called.
func TestGetOrganizationEscapesSlug(t *testing.T) {
	ctx, client := newLaunchChecksTestClient(t, nil)
	var gotPath string
	client.httpClient.Transport = organizationTransport(func(req *http.Request) (*http.Response, error) {
		gotPath = req.URL.EscapedPath()

		return nil, io.ErrClosedPipe
	})

	_, _ = client.GetOrganization(ctx, "../me?x#y")
	require.Equal(t, "/api/v1/organizations/..%2Fme%3Fx%23y", gotPath)
}

func TestGetOrganizationNotFound(t *testing.T) {
	for _, tc := range []struct {
		status   int
		notFound bool
	}{
		{http.StatusNotFound, true},
		{http.StatusInternalServerError, false},
	} {
		ctx, client := newLaunchChecksTestClient(t, nil)
		client.httpClient.Transport = organizationTransport(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader("{}")), Request: req}, nil
		})

		_, err := client.GetOrganization(ctx, "demo")
		require.ErrorContains(t, err, fmt.Sprintf("failed to get organization demo (status %d)", tc.status))
		require.Equal(t, tc.notFound, errors.Is(err, ErrOrganizationNotFound))
	}
}
