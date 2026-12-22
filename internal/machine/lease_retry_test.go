package machine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
)

func TestLeaseRefreshHTTPRetries(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"status":"success","data":{"nonce":"n1"}}`)
	}))
	defer server.Close()
	t.Setenv("FLY_FLAPS_BASE_URL", server.URL)
	client, err := flaps.NewWithOptions(t.Context(), flaps.NewClientOpts{Tokens: tokens.Parse("")})
	require.NoError(t, err)
	lm := newTestLeasableMachine(nil, &fly.Machine{ID: "m1"})
	lm.flapsClient = client
	lm.leaseNonce = "n1"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Run two iterations without sleeping and record the scheduled delays.
	var delays []time.Duration
	lm.retryDelay = func(d time.Duration) time.Duration {
		delays = append(delays, d)
		if len(delays) == 3 {
			cancel()
			return time.Hour
		}

		return 0
	}
	lm.refreshLeaseUntilCanceled(ctx, 13*time.Second, 4*time.Second)
	require.Equal(t, int32(2), attempts.Load())
	require.Equal(t, 250*time.Millisecond, delays[1])
	require.Greater(t, delays[2], 3*time.Second)

	// Direct callers still recover within a single RefreshLease call.
	attempts.Store(0)
	require.NoError(t, lm.RefreshLease(t.Context(), 13*time.Second))
	require.Equal(t, int32(2), attempts.Load())
}
