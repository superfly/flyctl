package server

import (
	"bytes"
	"context"
	"io"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/wg"
)

// probeServer holds one tunnel for acme whose probe never answers and which
// receives nothing, unless busy is set. A reconnected tunnel answers unless
// freshDead is set. It counts reconnects and records which tunnels were
// closed.
type probeServer struct {
	*server
	stale      *wg.Tunnel
	log        bytes.Buffer
	reconnects atomic.Int32
	connectErr error
	freshDead  bool
	// busy makes the stale tunnel receive bytes between every two reads.
	busy bool
	rx   atomic.Uint64
	// connectGate, when set, holds every connect until it is closed.
	connectGate chan struct{}

	mu     sync.Mutex
	closed []*wg.Tunnel
}

func newProbeServer(t *testing.T) *probeServer {
	t.Helper()

	old := probeTimeout
	probeTimeout = 50 * time.Millisecond
	t.Cleanup(func() { probeTimeout = old })

	stale := heldTunnel("interactive-test", "fdaa::a")
	ps := &probeServer{stale: stale}
	ps.server = &server{
		Options:          Options{Logger: log.New(&ps.log, "", 0)},
		tunnels:          map[tunnelKey]*wg.Tunnel{{orgSlug: "acme"}: stale},
		validatePeersNow: make(chan struct{}, 1),
		probeLookup: func(ctx context.Context, tunnel *wg.Tunnel) ([]net.IP, error) {
			if tunnel == stale || ps.freshDead {
				<-ctx.Done()

				return nil, context.Cause(ctx)
			}

			return []net.IP{net.ParseIP("fdaa::3")}, nil
		},
		receivedBytes: func(*wg.Tunnel) (uint64, bool) {
			if ps.busy {
				return ps.rx.Add(100), true
			}

			return ps.rx.Load(), true
		},
		connectTunnel: func(ctx context.Context, state *wg.WireGuardState) (*wg.Tunnel, error) {
			ps.reconnects.Add(1)
			if ps.connectGate != nil {
				select {
				case <-ps.connectGate:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			if ps.connectErr != nil {
				return nil, ps.connectErr
			}

			return &wg.Tunnel{State: state}, nil
		},
		closeTunnel: func(tunnel *wg.Tunnel) error {
			ps.mu.Lock()
			defer ps.mu.Unlock()
			ps.closed = append(ps.closed, tunnel)

			return nil
		},
	}

	return ps
}

func (ps *probeServer) closedTunnels() []*wg.Tunnel {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	return append([]*wg.Tunnel(nil), ps.closed...)
}

func TestProbeReconnectsADeadTunnel(t *testing.T) {
	ps := newProbeServer(t)

	require.NoError(t, ps.probeTunnel(context.Background(), "acme", ""))

	require.EqualValues(t, 1, ps.reconnects.Load())
	fresh := ps.tunnelFor("acme", "")
	require.NotSame(t, ps.stale, fresh)
	require.Same(t, ps.stale.State, fresh.State, "the reconnect reuses the peer instead of creating one")
	require.Len(t, ps.validatePeersNow, 1, "a failed probe still asks for peer validation")
	require.Contains(t, ps.log.String(), "probed: fdaa::3", "the log names the address the probe reached")

	require.Equal(t, []*wg.Tunnel{ps.stale}, ps.closedTunnels(), "the dead tunnel is closed, so its connections fail instead of hanging")
}

func TestProbeDoesNotReconnectABusyTunnel(t *testing.T) {
	ps := newProbeServer(t)
	ps.busy = true

	err := ps.probeTunnel(context.Background(), "acme", "")

	require.ErrorContains(t, err, `Error contacting Fly.io API when probing "acme": timed out`)
	require.Zero(t, ps.reconnects.Load(), "a reconnect would cut the connections using it")
	require.Same(t, ps.stale, ps.tunnelFor("acme", ""))
	require.Empty(t, ps.closedTunnels())
}

func TestProbeKeepsTheOldTunnelWhenTheNewOneDoesNotAnswer(t *testing.T) {
	ps := newProbeServer(t)
	ps.freshDead = true

	err := ps.probeTunnel(context.Background(), "acme", "")

	require.ErrorContains(t, err, `Error contacting Fly.io API when probing "acme": timed out`)
	require.EqualValues(t, 1, ps.reconnects.Load())
	require.Same(t, ps.stale, ps.tunnelFor("acme", ""))

	closed := ps.closedTunnels()
	require.Len(t, closed, 1, "the new tunnel is closed and the old one left alone")
	require.NotSame(t, ps.stale, closed[0])
}

func TestProbeReconnectsAtMostOncePerGap(t *testing.T) {
	ps := newProbeServer(t)
	ps.lastReconnect = map[tunnelKey]reconnectAttempt{{orgSlug: "acme"}: {at: time.Now(), from: ps.stale}}

	err := ps.probeTunnel(context.Background(), "acme", "")

	require.ErrorContains(t, err, `Error contacting Fly.io API when probing "acme": timed out`)
	require.Zero(t, ps.reconnects.Load())
	require.Same(t, ps.stale, ps.tunnelFor("acme", ""))
}

func TestProbeGapDoesNotCarryOverToARebuiltTunnel(t *testing.T) {
	ps := newProbeServer(t)
	// an earlier reconnect, whose result has since been replaced by a rebuild
	ps.lastReconnect = map[tunnelKey]reconnectAttempt{{orgSlug: "acme"}: {
		at:   time.Now(),
		from: heldTunnel("older", "fdaa::b"),
		to:   heldTunnel("replaced", "fdaa::c"),
	}}

	require.NoError(t, ps.probeTunnel(context.Background(), "acme", ""))
	require.EqualValues(t, 1, ps.reconnects.Load())
}

func TestProbeKeepsTheTunnelWhenReconnectingFails(t *testing.T) {
	ps := newProbeServer(t)
	ps.connectErr = io.ErrUnexpectedEOF

	err := ps.probeTunnel(context.Background(), "acme", "")

	require.ErrorContains(t, err, "timed out")
	require.EqualValues(t, 1, ps.reconnects.Load())
	require.Same(t, ps.stale, ps.tunnelFor("acme", ""))
}

func TestProbeDoesNotReconnectWhenTheCallerGaveUp(t *testing.T) {
	ps := newProbeServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	require.Error(t, ps.probeTunnel(ctx, "acme", ""))
	require.Zero(t, ps.reconnects.Load())
}

func TestConcurrentProbesShareOneReconnect(t *testing.T) {
	ps := newProbeServer(t)
	ps.connectGate = make(chan struct{})

	errs := make(chan error, 2)
	probe := func() { errs <- ps.probeTunnel(context.Background(), "acme", "") }

	go probe()
	require.Eventually(t, func() bool { return ps.reconnects.Load() == 1 }, 5*time.Second, time.Millisecond)

	// the second probe fails on the old tunnel while the first is still
	// reconnecting, then waits for it
	go probe()
	time.Sleep(3 * probeTimeout)
	close(ps.connectGate)

	require.NoError(t, <-errs)
	require.NoError(t, <-errs, "the probe that lost the race uses the new tunnel")
	require.EqualValues(t, 1, ps.reconnects.Load())
}

func TestReconnectDoesNotHoldTheServerLock(t *testing.T) {
	ps := newProbeServer(t)
	ps.connectGate = make(chan struct{})

	probed := make(chan struct{})
	go func() {
		_ = ps.probeTunnel(context.Background(), "acme", "")
		close(probed)
	}()
	defer func() {
		close(ps.connectGate)
		<-probed
	}()

	require.Eventually(t, func() bool { return ps.reconnects.Load() == 1 }, 5*time.Second, time.Millisecond)

	looked := make(chan struct{})
	go func() {
		ps.tunnelFor("other", "")
		close(looked)
	}()

	select {
	case <-looked:
	case <-time.After(time.Second):
		t.Fatal("another org's lookup waited on the reconnect")
	}
}
