package preflight

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/avast/retry-go/v4"
	"github.com/stretchr/testify/require"
)

// The Machine can be started before the proxy can reach it. Retry only the
// readiness GET, never the launch. A response from the wrong app must fail.
func checkStarterResponse(ctx context.Context, transport http.RoundTripper, url, want string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	client := http.Client{
		Transport:     transport,
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}

	return retry.Do(func() error {
		resp, err := client.Do(req)
		if err != nil {
			var op *net.OpError
			if errors.As(err, &op) || errors.Is(err, io.EOF) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}

			return retry.Unrecoverable(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			err := fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
			switch resp.StatusCode {
			case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
				return err
			default:
				return retry.Unrecoverable(err)
			}
		}

		body, err := io.ReadAll(io.LimitReader(resp.Body, int64(len(want)+1)))
		if err != nil {
			return retry.Unrecoverable(err)
		}
		if string(body) != want {
			return retry.Unrecoverable(fmt.Errorf("unexpected response from %s, wanted %q", url, want))
		}

		return nil
	}, retry.Context(ctx), retry.Attempts(6), retry.Delay(time.Second),
		retry.DelayType(retry.BackOffDelay), retry.MaxDelay(8*time.Second), retry.LastErrorOnly(true))
}

type starterTransport func(*http.Request) (*http.Response, error)

func (f starterTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestStarterResponse(t *testing.T) {
	const url = "https://starter.invalid/"
	const want = "hello from nuxt"
	for _, tc := range []struct {
		name     string
		statuses []int
		body     string
		wantErr  string
	}{
		{"ready", []int{200}, want, ""},
		{"proxy recovers", []int{502, 503, 504, 200}, want, ""},
		{"connection closed", []int{0, 200}, want, ""},
		{"redirect", []int{302}, want, "HTTP 302"},
		{"not found", []int{404}, want, "HTTP 404"},
		{"app error", []int{500}, want, "HTTP 500"},
		{"wrong body after startup", []int{502, 200}, want + "!", "unexpected response"},
		{"never ready", []int{502, 502, 502, 502, 502, 502}, want, "HTTP 502"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				transport := starterTransport(func(req *http.Request) (*http.Response, error) {
					require.Equal(t, http.MethodGet, req.Method)
					require.Equal(t, url, req.URL.String())
					require.Less(t, calls, len(tc.statuses))
					status := tc.statuses[calls]
					calls++
					if status == 0 {
						return nil, io.EOF
					}

					return &http.Response{
						StatusCode: status,
						Header:     http.Header{"Location": {"/elsewhere"}},
						Body:       io.NopCloser(strings.NewReader(tc.body)),
					}, nil
				})
				err := checkStarterResponse(t.Context(), transport, url, want)
				if tc.wantErr == "" {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, tc.wantErr)
				}
				require.Equal(t, len(tc.statuses), calls)
			})
		})
	}
}

func TestStarterResponseDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		transport := starterTransport(func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()

			return nil, req.Context().Err()
		})
		err := checkStarterResponse(t.Context(), transport, "https://starter.invalid/", "hello")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 30*time.Second, time.Since(start))
	})
}
