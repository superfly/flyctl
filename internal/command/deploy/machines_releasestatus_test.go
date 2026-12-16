package deploy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/uiex"
)

func TestIsRetryableReleaseStatusError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "nil error is not retried",
			err:  nil,
			want: false,
		},
		{
			name: "502 from the proxy is retried",
			err:  &uiex.StatusError{Op: "update release", StatusCode: 502, Body: "<html>502 Bad Gateway</html>"},
			want: true,
		},
		{
			// The failure that motivated this retry: HAProxy in front of api.fly.io
			// gives up on the backend and serves its own 504 page.
			name: "504 from the proxy is retried",
			err:  &uiex.StatusError{Op: "update release", StatusCode: 504, Body: "<html>504 Gateway Time-out</html>"},
			want: true,
		},
		{
			name: "500 is retried",
			err:  &uiex.StatusError{Op: "update release", StatusCode: 500, Body: "boom"},
			want: true,
		},
		{
			name: "wrapped 5xx is still retried",
			err:  fmt.Errorf("updating release: %w", &uiex.StatusError{Op: "update release", StatusCode: 503, Body: "unavailable"}),
			want: true,
		},
		{
			name: "401 is not retried",
			err:  &uiex.StatusError{Op: "update release", StatusCode: 401, Body: "unauthorized"},
			want: false,
		},
		{
			name: "404 is not retried",
			err:  &uiex.StatusError{Op: "update release", StatusCode: 404, Body: "not found"},
			want: false,
		},
		{
			name: "422 is not retried",
			err:  &uiex.StatusError{Op: "update release", StatusCode: 422, Body: "the release has already finished"},
			want: false,
		},
		{
			name: "user interrupt is not retried",
			err:  context.Canceled,
			want: false,
		},
		{
			name: "deadline exceeded is not retried",
			err:  context.DeadlineExceeded,
			want: false,
		},
		{
			// No response was ever produced, so there is nothing to inspect a status
			// code on. These are transport-level and worth another attempt.
			name: "connection failure is retried",
			err:  &net.OpError{Op: "dial", Err: errors.New("connection reset by peer")},
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isRetryableReleaseStatusError(tc.err))
		})
	}
}

func TestStatusErrorMessageIsUnchanged(t *testing.T) {
	// The message must keep matching what callers and users saw before StatusError
	// was introduced, so error output and any log scraping stay stable.
	err := &uiex.StatusError{
		Op:         "update release",
		StatusCode: 504,
		Body:       "<html><body><h1>504 Gateway Time-out</h1>\nThe server didn't respond in time.\n</body></html>",
	}

	assert.Equal(t,
		"failed to update release (status 504): <html><body><h1>504 Gateway Time-out</h1>\nThe server didn't respond in time.\n</body></html>",
		err.Error(),
	)
}

func TestStatusErrorRetryable(t *testing.T) {
	assert.False(t, (&uiex.StatusError{StatusCode: 499}).Retryable())
	assert.True(t, (&uiex.StatusError{StatusCode: 500}).Retryable())
	assert.True(t, (&uiex.StatusError{StatusCode: 599}).Retryable())
}

type stalledReleaseBody struct{ ctx context.Context }

func (b stalledReleaseBody) Read([]byte) (int, error) {
	<-b.ctx.Done()

	return 0, context.Cause(b.ctx)
}

func TestReleaseStatusAttemptTimeout(t *testing.T) {
	for _, tc := range []struct {
		name          string
		stalls        int
		bodyStatus    int
		parentTimeout time.Duration
		cancelAfter   time.Duration
		wantCalls     int
		wantElapsed   time.Duration
		wantErr       error
	}{
		{name: "stalled request recovers", stalls: 1, wantCalls: 2, wantElapsed: 30_500 * time.Millisecond},
		{name: "stalled body recovers", stalls: 1, bodyStatus: http.StatusOK, wantCalls: 2, wantElapsed: 30_500 * time.Millisecond},
		{name: "stalled 422 body", stalls: 1, bodyStatus: http.StatusUnprocessableEntity, wantCalls: 1, wantElapsed: 30 * time.Second, wantErr: context.DeadlineExceeded},
		{name: "exhausted", stalls: 3, wantCalls: 3, wantElapsed: 91_500 * time.Millisecond, wantErr: context.DeadlineExceeded},
		{name: "parent deadline", stalls: 1, parentTimeout: time.Second, wantCalls: 1, wantElapsed: time.Second, wantErr: context.DeadlineExceeded},
		{name: "parent canceled", stalls: 1, cancelAfter: time.Second, wantCalls: 1, wantElapsed: time.Second, wantErr: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := config.NewContext(t.Context(), &config.Config{Tokens: &tokens.Tokens{}})
				ctx, cancel := context.WithTimeout(ctx, cmp.Or(tc.parentTimeout, 2*time.Minute))
				defer cancel()
				if tc.cancelAfter > 0 {
					time.AfterFunc(tc.cancelAfter, cancel)
				}
				calls := 0
				client, err := uiex.NewWithOptions(ctx, uiex.NewClientOpts{
					BaseURL: &url.URL{Scheme: "https", Host: "api.test"},
					Transport: updateOutcomeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
						calls++
						require.Equal(t, http.MethodPatch, req.Method)
						require.Equal(t, "/api/v1/releases/rel_test", req.URL.Path)
						require.NoError(t, req.Context().Err())
						if calls > tc.stalls {
							return machineResponse(req, "{}"), nil
						}
						if tc.bodyStatus != 0 {
							return &http.Response{
								StatusCode: tc.bodyStatus,
								Header:     make(http.Header),
								Body:       io.NopCloser(stalledReleaseBody{req.Context()}),
								Request:    req,
							}, nil
						}
						<-req.Context().Done()

						return nil, fmt.Errorf("waiting for response: %w", req.Context().Err())
					}),
				})
				require.NoError(t, err)
				md := &machineDeployment{app: &flaps.App{}, releaseId: "rel_test", uiexClient: client}
				start := time.Now()
				err = md.updateReleaseInBackend(ctx, "running", nil)
				require.ErrorIs(t, err, tc.wantErr)
				require.Equal(t, tc.wantCalls, calls)
				require.Equal(t, tc.wantElapsed, time.Since(start))
				if tc.bodyStatus == http.StatusUnprocessableEntity {
					var statusErr *uiex.StatusError
					require.ErrorAs(t, err, &statusErr)
					require.Equal(t, tc.bodyStatus, statusErr.StatusCode)
				}
			})
		})
	}
}
