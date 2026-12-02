package server

import (
	"context"
	"io"
	"log"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/wg"
)

// probeServer holds one tunnel for acme whose probe fails until it has been
// reconnected, and counts reconnects.
type probeServer struct {
	*server
	stale      *wg.Tunnel
	reconnects int
	connectErr error
}

func newProbeServer(t *testing.T) *probeServer {
	t.Helper()

	old := probeTimeout
	probeTimeout = 50 * time.Millisecond
	t.Cleanup(func() { probeTimeout = old })

	stale := heldTunnel("interactive-test", "fdaa::a")
	ps := &probeServer{stale: stale}
	ps.server = &server{
		Options:          Options{Logger: log.New(io.Discard, "", 0)},
		tunnels:          map[tunnelKey]*wg.Tunnel{{orgSlug: "acme"}: stale},
		validatePeersNow: make(chan struct{}, 1),
		probeLookup: func(ctx context.Context, tunnel *wg.Tunnel) error {
			if tunnel == stale {
				<-ctx.Done()

				return context.Cause(ctx)
			}

			return nil
		},
		connectTunnel: func(_ context.Context, state *wg.WireGuardState) (*wg.Tunnel, error) {
			ps.reconnects++
			if ps.connectErr != nil {
				return nil, ps.connectErr
			}

			return &wg.Tunnel{State: state}, nil
		},
		closeTunnel: func(*wg.Tunnel) error { return nil },
	}

	return ps
}

func TestProbeReconnectsADeadTunnel(t *testing.T) {
	ps := newProbeServer(t)

	require.NoError(t, ps.probeTunnel(context.Background(), "acme", ""))

	require.Equal(t, 1, ps.reconnects)
	fresh := ps.tunnelFor("acme", "")
	require.NotSame(t, ps.stale, fresh)
	require.Same(t, ps.stale.State, fresh.State, "the reconnect reuses the peer instead of creating one")
	require.Len(t, ps.validatePeersNow, 1, "a failed probe still asks for peer validation")
}

func TestProbeReconnectsAtMostOncePerGap(t *testing.T) {
	ps := newProbeServer(t)
	ps.lastReconnect = map[tunnelKey]time.Time{{orgSlug: "acme"}: time.Now()}

	err := ps.probeTunnel(context.Background(), "acme", "")

	require.ErrorContains(t, err, `Error contacting Fly.io API when probing "acme": timed out`)
	require.Zero(t, ps.reconnects)
	require.Same(t, ps.stale, ps.tunnelFor("acme", ""))
}

func TestProbeKeepsTheTunnelWhenReconnectingFails(t *testing.T) {
	ps := newProbeServer(t)
	ps.connectErr = io.ErrUnexpectedEOF

	err := ps.probeTunnel(context.Background(), "acme", "")

	require.ErrorContains(t, err, "timed out")
	require.Equal(t, 1, ps.reconnects)
	require.Same(t, ps.stale, ps.tunnelFor("acme", ""))
}

func TestProbeDoesNotReconnectWhenTheCallerGaveUp(t *testing.T) {
	ps := newProbeServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	require.Error(t, ps.probeTunnel(ctx, "acme", ""))
	require.Zero(t, ps.reconnects)
}
