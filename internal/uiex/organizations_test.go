package uiex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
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
