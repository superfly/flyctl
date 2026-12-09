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
)

type organizationTransport func(*http.Request) (*http.Response, error)

func (f organizationTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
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
