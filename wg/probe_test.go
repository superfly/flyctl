package wg

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

func probeGateway(t *testing.T, psk string) (*WireGuardState, *netstack.Net, string, func()) {
	t.Helper()
	pub, priv := testKeypair(t)
	gwPub, gwPriv := testKeypair(t)
	var sk PrivateKey
	var pk PublicKey
	require.NoError(t, sk.UnmarshalText([]byte(gwPriv)))
	require.NoError(t, pk.UnmarshalText([]byte(pub)))
	ip := netip.MustParseAddr("fdaa:1:1::3")
	tun, stack, err := netstack.CreateNetTUN([]netip.Addr{ip}, nil, 1420)
	require.NoError(t, err)
	gateway := device.NewDevice(tun, conn.NewDefaultBind(), device.NewLogger(device.LogLevelSilent, ""))
	t.Cleanup(gateway.Close)
	peer := fmt.Sprintf("public_key=%s\nallowed_ip=fdaa:1:1::100/120\n", pk.ToHex())
	if psk != "" {
		var key PresharedKey
		require.NoError(t, key.UnmarshalText([]byte(psk)))
		peer += "preshared_key=" + key.ToHex() + "\n"
	}
	require.NoError(t, gateway.IpcSet("private_key="+sk.ToHex()+"\n"+peer))
	require.NoError(t, gateway.Up())
	conf, err := gateway.IpcGet()
	require.NoError(t, err)
	_, rest, ok := strings.Cut(conf, "listen_port=")
	require.True(t, ok)
	port, _, _ := strings.Cut(rest, "\n")

	listener, err := stack.ListenTCPAddrPort(netip.AddrPortFrom(ip, 53))
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			d := dns.Conn{Conn: c}
			if q, err := d.ReadMsg(); err == nil && len(q.Question) == 1 && q.Question[0].Name == "_api.internal." {
				_ = d.WriteMsg(new(dns.Msg).SetReply(q))
			}
			_ = c.Close()
		}
	}()

	state := &WireGuardState{LocalPublic: pub, LocalPrivate: priv, Peer: fly.CreatedWireGuardPeer{Pubkey: gwPub, Peerip: "fdaa:1:1::101"}}
	// Forget just the gateway's session without interrupting its TCP stack.
	reset := func() { require.NoError(t, gateway.IpcSet("replace_peers=true\n"+peer)) }

	return state, stack, port, reset
}

func TestProbeAfterGatewayLostSession(t *testing.T) {
	state, stack, port, reset := probeGateway(t, "")
	tunnel, err := newTunnel(t.Context(), state, state.TunnelConfig(), "127.0.0.1:"+port, nil)
	require.NoError(t, err)
	defer tunnel.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 16*time.Second)
	defer cancel()
	_, err = tunnel.Probe(ctx)
	require.NoError(t, err)
	require.Zero(t, tunnel.lastProbeHandshake)

	echo, err := stack.ListenTCPAddrPort(netip.MustParseAddrPort("[fdaa:1:1::3]:2222"))
	require.NoError(t, err)
	defer echo.Close()
	stream, err := tunnel.DialContext(ctx, "tcp", "[fdaa:1:1::3]:2222")
	require.NoError(t, err)
	remote, err := echo.Accept()
	require.NoError(t, err)
	defer remote.Close()

	// An unrelated timeout must leave a live stream alone. A successful
	// probe supersedes it even after the stream closes.
	tunnel.lastProbeTimeout = time.Now()
	_, err = tunnel.Probe(ctx)
	require.NoError(t, err)
	require.Zero(t, tunnel.lastProbeHandshake)
	require.NoError(t, remote.SetReadDeadline(time.Now().Add(2*time.Second)))
	_, err = stream.Write([]byte("ping"))
	require.NoError(t, err)
	var b [4]byte
	_, err = io.ReadFull(remote, b[:])
	require.NoError(t, err)
	require.Equal(t, "ping", string(b[:]))
	require.NoError(t, stream.Close())
	require.False(t, tunnel.retryProbeHandshake(ctx))

	reset()
	first, failed := WithTunnelTrace(ctx, testTraceparent)
	_, err = tunnel.Probe(first)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.True(t, failed.DNSDial.Failed)
	require.Zero(t, failed.DNSExchange.Start)
	require.NotNil(t, failed.LastHandshake)
	require.Positive(t, *failed.LastHandshake)
	require.NotZero(t, tunnel.lastProbeTimeout)
	require.Zero(t, tunnel.lastProbeHandshake, "a timeout alone should not send anything")
	second, recovered := WithTunnelTrace(ctx, testTraceparent)
	_, err = tunnel.Probe(second)
	require.NoError(t, err)
	require.True(t, recovered.HandshakeRetry)
	require.NotZero(t, tunnel.lastProbeHandshake)
}

// NewTokenProbeTunnel exposes the loopback fixture to the external test,
// which imports the agent (itself a user of wg).
func NewTokenProbeTunnel(t *testing.T, direct, withPSK bool) (*Tunnel, net.Listener, func()) {
	t.Helper()
	var psk string
	if withPSK {
		psk = testPresharedKey(t)
	}
	state, stack, port, reset := probeGateway(t, psk)
	result := tokenResult{
		Type: "ok", PeerIP: state.Peer.Peerip, DNS: "fdaa:1:1::3",
		PSK: psk, ExpiresAt: time.Now().Add(time.Hour).Unix(),
	}
	gw := &fakeTokenGateway{pubkeys: []string{state.Peer.Pubkey}, answers: []tokenResult{result}}
	if direct {
		gw.answers[0].Direct = "127.0.0.1"
		// Tests using the direct gateway port run serially.
		old := tokenGatewayUDPPort
		t.Cleanup(func() { tokenGatewayUDPPort = old })
		n, err := strconv.Atoi(port)
		require.NoError(t, err)
		tokenGatewayUDPPort = n
	} else {
		udp, err := net.Dial("udp4", "127.0.0.1:"+port)
		require.NoError(t, err)
		t.Cleanup(func() { _ = udp.Close() })
		gw.wireguard = udp
	}
	startTokenGateway(t, gw)

	// Only the auth exchange can supply the peer and preshared key.
	client := &WireGuardState{LocalPublic: state.LocalPublic, LocalPrivate: state.LocalPrivate}
	tunnel, err := ConnectToken(t.Context(), client, gw.endpoint(), &TokenAuth{
		Token: func() string { return "FlyV1 fm2_test" }, OrgSlug: "acme",
	}, direct)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tunnel.Close() })
	t.Cleanup(func() {
		require.Equal(t, 1, gw.connections())
		require.EqualValues(t, 1, gw.active.Load(), "original control connection must stay open")
	})
	require.True(t, tunnel.Ephemeral())
	require.Equal(t, psk, tunnel.Provision().PresharedKey)
	ln, err := stack.ListenTCPAddrPort(netip.MustParseAddrPort("[fdaa:1:1::3]:22"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	return tunnel, ln, reset
}

func localProbeTunnel(t *testing.T) *Tunnel {
	t.Helper()
	sink, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = sink.Close() })
	pub, priv := testKeypair(t)
	gwPub, _ := testKeypair(t)
	state := &WireGuardState{LocalPublic: pub, LocalPrivate: priv, Peer: fly.CreatedWireGuardPeer{Pubkey: gwPub, Peerip: "fdaa:1:1::101"}}
	// Keep DNS inside the tunnel's own TCP stack.
	cfg := state.TunnelConfig()
	cfg.DNS = cfg.LocalNetwork.IP
	tunnel, err := newTunnel(t.Context(), state, cfg, sink.LocalAddr().String(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tunnel.Close() })

	return tunnel
}

func TestProbeDNSExchange(t *testing.T) {
	tunnel := localProbeTunnel(t)
	tunnel.probeSuccesses = 1
	listener, err := tunnel.net.ListenTCP(&net.TCPAddr{IP: tunnel.dnsIP, Port: 53})
	require.NoError(t, err)
	defer listener.Close()

	// Accept the query but never reply. The probe must close its connection.
	probe := func(ctx context.Context, onQuery func()) error {
		t.Helper()
		done := make(chan error, 1)
		go func() {
			c, err := listener.Accept()
			if err != nil {
				done <- err
				return
			}
			defer c.Close()
			d := dns.Conn{Conn: c}
			if _, err := d.ReadMsg(); err != nil {
				done <- err
				return
			}
			onQuery()
			_, err = io.Copy(io.Discard, c)
			done <- err
		}()
		_, err := tunnel.Probe(ctx)
		select {
		case e := <-done:
			require.NoError(t, e)
		case <-time.After(time.Second):
			t.Fatal("DNS exchange did not close")
		}

		return err
	}

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	require.True(t, isTimeout(probe(ctx, func() {})))
	require.Less(t, time.Since(start), 1500*time.Millisecond)
	require.Zero(t, tunnel.lastProbeTimeout)

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	start = time.Now()
	require.ErrorIs(t, probe(ctx, stop), context.Canceled)
	require.Less(t, time.Since(start), 1500*time.Millisecond)
	require.Zero(t, tunnel.lastProbeTimeout)

	// A DNS read timeout while the caller is still waiting enables recovery.
	require.ErrorContains(t, probe(t.Context(), func() {}), ":53: i/o timeout")
	require.True(t, tunnel.retryProbeHandshake(t.Context()))
}

func TestProbeReprovision(t *testing.T) {
	tunnel := localProbeTunnel(t)
	tunnel.wsProxyAddr = tunnel.endpointAddr
	ctx := t.Context()

	// Both devices will have one success. The count alone can't
	// distinguish the old device's outstanding probes.
	tunnel.probeSuccesses = 1
	oldTimeout, _ := tunnel.beginProbe(ctx)
	oldSuccess, _ := tunnel.beginProbe(ctx)
	tunnel.lastProbeTimeout = time.Now()
	handshake := time.Now()
	tunnel.lastProbeHandshake = handshake

	pub, _ := testKeypair(t)
	tunnel.reprovision(&TokenProvision{GatewayPubkey: pub, PeerIP: testTokenPeerIP, DNS: "fdaa:0:18::3"})
	require.NoError(t, tunnel.Err())
	require.Zero(t, tunnel.probeSuccesses)
	require.Zero(t, tunnel.lastProbeTimeout)

	current, _ := tunnel.beginProbe(ctx)
	tunnel.finishProbe(current, nil, true)
	tunnel.finishProbe(oldTimeout, context.DeadlineExceeded, true)
	require.Zero(t, tunnel.lastProbeTimeout)

	current, _ = tunnel.beginProbe(ctx)
	tunnel.finishProbe(current, context.DeadlineExceeded, true)
	tunnel.finishProbe(oldSuccess, nil, true)
	require.NotZero(t, tunnel.lastProbeTimeout)
	require.Equal(t, handshake, tunnel.lastProbeHandshake)
	require.False(t, tunnel.retryProbeHandshake(ctx), "cooldown spans device replacements")
}

func TestProbeTimeoutOrdering(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var tunnel Tunnel
		ctx := t.Context()
		tunnel.probeSuccesses = 1

		// All three probes start in the same clock tick. Only the last
		// one starts after the successful lookup.
		first, _ := tunnel.beginProbe(ctx)
		second, _ := tunnel.beginProbe(ctx)
		tunnel.finishProbe(second, nil, true)
		next, _ := tunnel.beginProbe(ctx)

		time.Sleep(5 * time.Second)
		tunnel.finishProbe(first, context.DeadlineExceeded, true)
		require.Zero(t, tunnel.lastProbeTimeout, "a concurrent success supersedes the timeout")
		tunnel.finishProbe(next, context.DeadlineExceeded, true)
		require.NotZero(t, tunnel.lastProbeTimeout, "the next timeout must count")
	})
}

func TestProbeNetstackDialTimeoutEnablesHandshakeRecovery(t *testing.T) {
	for _, tt := range []struct {
		name         string
		err          error
		callerActive bool
		wantRetry    bool
	}{
		{name: "timeout", err: &net.OpError{Op: "dial", Err: errors.New("i/o timeout")}, callerActive: true, wantRetry: true},
		{name: "caller canceled", err: &net.OpError{Op: "dial", Err: errors.New("i/o timeout")}},
		{name: "refused", err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}, callerActive: true},
		{name: "aborted", err: &net.OpError{Op: "connect", Err: errors.New("operation aborted")}, callerActive: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tunnel := localProbeTunnel(t)
			tunnel.probeSuccesses = 1
			attempt, _ := tunnel.beginProbe(t.Context())
			tunnel.finishProbe(attempt, tt.err, tt.callerActive)
			require.Equal(t, tt.wantRetry, tunnel.retryProbeHandshake(t.Context()))
		})
	}
}

func (t *Tunnel) retryProbeHandshake(ctx context.Context) bool {
	_, retried := t.beginProbe(ctx)

	return retried
}

func TestProbeHandshakeLimits(t *testing.T) {
	tunnel := localProbeTunnel(t)
	ctx := t.Context()
	tunnel.lastProbeTimeout = time.Now()
	require.False(t, tunnel.retryProbeHandshake(ctx), "cold tunnel")
	tunnel.probeSuccesses = 1
	tunnel.lastProbeTimeout = time.Time{}
	_, err := tunnel.Probe(ctx)
	require.Error(t, err)
	require.NotErrorIs(t, err, context.DeadlineExceeded)
	require.Zero(t, tunnel.lastProbeTimeout, "permanent errors must not trigger a handshake")

	tunnel.lastProbeTimeout = time.Now()
	expired, stop := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer stop()
	previous := tunnel.lastProbeTimeout
	_, err = tunnel.Probe(expired)
	require.Error(t, err)
	require.Equal(t, previous, tunnel.lastProbeTimeout)
	require.Zero(t, tunnel.lastProbeHandshake)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.False(t, tunnel.retryProbeHandshake(canceled))

	var attempts atomic.Int32
	var group sync.WaitGroup
	for range 16 {
		group.Go(func() {
			if tunnel.retryProbeHandshake(ctx) {
				attempts.Add(1)
			}
		})
	}
	group.Wait()
	require.EqualValues(t, 1, attempts.Load())
	tunnel.lastProbeHandshake = time.Now().Add(-29 * time.Second)
	require.False(t, tunnel.retryProbeHandshake(ctx))
	tunnel.lastProbeHandshake = time.Now().Add(-31 * time.Second)
	tunnel.lastProbeTimeout = time.Now().Add(-31 * time.Second)
	require.False(t, tunnel.retryProbeHandshake(ctx), "old timeout")
	tunnel.lastProbeTimeout = time.Now()
	require.True(t, tunnel.retryProbeHandshake(ctx))
	require.NoError(t, tunnel.Close())
	tunnel.lastProbeHandshake = time.Time{}
	require.False(t, tunnel.retryProbeHandshake(ctx))
}
