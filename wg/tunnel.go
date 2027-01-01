package wg

import (
	"bufio"
	"bytes"
	"context"
	crand "crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/miekg/dns"
	fly "github.com/superfly/fly-go"
	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

const DefaultTokenGateway = "gateway.machines.dev"

// tokenGatewayUDPPort is where a token gateway's direct IP takes WireGuard.
// A variable so tests can point it at a local listener.
var tokenGatewayUDPPort = 51820

type Tunnel struct {
	traceID [16]byte

	// mu guards everything below it. Token-mode tunnels replace their
	// device, netstack and addresses when an anycast reconnect lands on a
	// different gateway; legacy tunnels keep their original device and addresses.
	mu     sync.RWMutex
	dev    *device.Device
	tun    tun.Device
	net    *netstack.Net
	dnsIP  net.IP
	State  *WireGuardState
	Config *Config

	// endpointAddr is what the WireGuard device sends to: the gateway's
	// UDP address, or the local websocket proxy's plugboard port.
	endpointAddr string
	wscancel     func()
	resolv       *net.Resolver

	// conns are the connections dialed through the current netstack. They
	// die with it: closing the device doesn't reset their endpoints, so
	// without this they'd hang instead of failing.
	conns map[*tunnelConn]struct{}

	// A timed-out probe of a previously working tunnel can prompt a
	// handshake on the next probe.
	probeSuccesses                       uint64
	lastProbeTimeout, lastProbeHandshake time.Time

	// token mode
	ephemeral bool
	wswg      *WsWgProxy
	done      chan struct{}
	doneOnce  sync.Once
	err       error
	// wsProxyAddr is the local websocket proxy (127.0.0.1:port), which relays
	// WireGuard over the websocket to the gateway
	wsProxyAddr string
	// use gateway's direct IP as endpoint if it has one.
	udp bool
}

func Connect(ctx context.Context, state *WireGuardState) (*Tunnel, error) {
	return doConnect(ctx, state, false)
}

func doConnect(ctx context.Context, state *WireGuardState, wswg bool) (*Tunnel, error) {
	cfg := state.TunnelConfig()
	fmt.Println("wg connect", cfg.DNS, cfg.Endpoint, cfg.LocalNetwork.IP, cfg.RemoteNetwork.IP)

	endpointHost, endpointPort, err := net.SplitHostPort(cfg.Endpoint)
	if err != nil {
		return nil, err
	}

	var endpointAddr string
	var wscancel context.CancelFunc
	if wswg {
		lifetimeCtx, cancel := context.WithCancelCause(context.Background())
		wscancel = func() { cancel(fmt.Errorf("WireGuard websocket tunnel closed: %w", context.Canceled)) }
		port, err := websocketConnect(ctx, lifetimeCtx, endpointHost)
		if err != nil {
			wscancel()

			return nil, err
		}

		endpointAddr = fmt.Sprintf("127.0.0.1:%d", port)
	} else {
		tr := TunnelTraceFromContext(ctx)
		if tr != nil {
			tr.EndpointLookup.Start = time.Now()
		}
		endpointIPs, err := net.DefaultResolver.LookupIPAddr(ctx, endpointHost)
		if tr != nil {
			tr.EndpointLookup.Finish(err)
			if err != nil {
				tr.EndpointFailure = endpointLookupFailure(err, false)
			}
		}
		if err != nil {
			return nil, err
		}

		endpointIP := endpointIPs[rand.Intn(len(endpointIPs))].IP
		endpointAddr = net.JoinHostPort(endpointIP.String(), endpointPort)
	}

	tunnel, err := newTunnel(ctx, state, cfg, endpointAddr, wscancel)
	if err != nil {
		if wscancel != nil {
			wscancel()
		}

		return nil, err
	}

	return tunnel, nil
}

// ConnectToken establishes a WireGuard tunnel to a token-provisioning
// gateway. There's no pre-existing peer: the state's keys plus the auth
// packet are presented over the websocket and the gateway allocates our
// address inline. The state's Peer and DNS are filled in from the gateway's
// answer (and updated again if an anycast reconnect re-provisions us).
//
// With udp, WireGuard goes straight to the gateway's direct IP over UDP when
// the gateway gives one, and the websocket only carries the token exchange,
// refreshes and reconnects. Otherwise, or without a direct IP, WireGuard is
// relayed over the websocket.
func ConnectToken(ctx context.Context, state *WireGuardState, endpoint string, auth *TokenAuth, udp bool) (*Tunnel, error) {
	auth.Pubkey = state.LocalPublic
	if state.Name == "" {
		state.Name = TokenPeerName(state.LocalPublic)
	}

	lifetimeCtx, wscancel := context.WithCancel(context.Background())

	wswg, err := websocketConnectAuth(ctx, lifetimeCtx, endpoint, auth)
	if err != nil {
		wscancel()

		return nil, err
	}

	// the proxy isn't running yet, so its state is ours to read and the
	// callbacks are in place before any reconnect can happen
	port, err := wswg.Port()
	if err != nil {
		wscancel()
		wswg.close()

		return nil, err
	}

	prov := wswg.prov
	applyProvision(state, endpoint, prov)

	wsProxyAddr := fmt.Sprintf("127.0.0.1:%d", port)
	endpointAddr := tokenEndpoint(udp, wsProxyAddr, prov)
	log.Printf("sending WireGuard for peer %s to %s", prov.PeerIP, endpointAddr)

	tunnel, err := newTunnel(ctx, state, tokenTunnelConfig(state, prov), endpointAddr, wscancel)
	if err != nil {
		wscancel()
		wswg.close()

		return nil, err
	}

	tunnel.ephemeral = true
	tunnel.wswg = wswg
	tunnel.wsProxyAddr = wsProxyAddr
	tunnel.udp = udp

	wswg.setCallbacks(tunnel.reprovision, tunnel.fail)
	wswg.start(lifetimeCtx, endpoint)

	return tunnel, nil
}

// tokenEndpoint is where a token-mode device sends WireGuard: the gateway's
// direct IP when udp is on and the gateway gave one, else the websocket
// proxy (wsProxyAddr).
func tokenEndpoint(udp bool, wsProxyAddr string, prov *TokenProvision) string {
	if udp && prov.Direct != "" {
		return net.JoinHostPort(prov.Direct, strconv.Itoa(tokenGatewayUDPPort))
	}

	return wsProxyAddr
}

func applyProvision(state *WireGuardState, endpoint string, prov *TokenProvision) {
	state.Peer = fly.CreatedWireGuardPeer{
		Peerip:     prov.PeerIP,
		Endpointip: endpoint,
		Pubkey:     prov.GatewayPubkey,
	}
	state.DNS = prov.DNS
	// TunnelConfig takes it from here; empty clears one from an earlier
	// provision
	state.PresharedKey = prov.PresharedKey
}

func tokenTunnelConfig(state *WireGuardState, prov *TokenProvision) *Config {
	cfg := state.TunnelConfig()

	// the gateway tells us where the network's resolver is; the derived
	// fdaa:net::3 default is the same thing, but trust the gateway
	if ip := net.ParseIP(prov.DNS); ip != nil {
		cfg.DNS = ip
	}

	return cfg
}

func newTunnel(ctx context.Context, state *WireGuardState, cfg *Config, endpointAddr string, wscancel context.CancelFunc) (*Tunnel, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	tr := TunnelTraceFromContext(ctx)
	if tr != nil {
		tr.DeviceStart.Start = time.Now()
	}
	dev, tunDev, gNet, err := startDevice(ctx, cfg, endpointAddr)
	if tr != nil {
		tr.DeviceStart.Finish(err)
	}
	if err != nil {
		return nil, err
	}

	t := &Tunnel{
		dev:          dev,
		tun:          tunDev,
		net:          gNet,
		dnsIP:        cfg.DNS,
		Config:       cfg,
		State:        state,
		endpointAddr: endpointAddr,
		wscancel:     wscancel,
		conns:        make(map[*tunnelConn]struct{}),
		done:         make(chan struct{}),
	}

	crand.Read(t.traceID[:])

	t.resolv = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			fmt.Println("resolver.Dial", network, address)

			gNet, dnsIP, err := t.netstack()
			if err != nil {
				return nil, err
			}

			return gNet.DialContext(ctx, "tcp", net.JoinHostPort(dnsIP.String(), "53"))
		},
	}

	return t, nil
}

// startDevice builds a userspace WireGuard device (and the netstack behind
// it) for cfg, pointed at endpointAddr, and brings it up.
func startDevice(ctx context.Context, cfg *Config, endpointAddr string) (*device.Device, tun.Device, *netstack.Net, error) {
	addr, ok := netip.AddrFromSlice(cfg.LocalNetwork.IP)
	if !ok {
		return nil, nil, nil, fmt.Errorf("could not generate local network addr from IP %s: ", cfg.LocalNetwork.IP)
	}

	dnsIP, ok := netip.AddrFromSlice(cfg.DNS)
	if !ok {
		return nil, nil, nil, fmt.Errorf("could not generate DNS addr from IP %s: ", cfg.DNS)
	}

	mtu := cfg.MTU
	if mtu == 0 {
		mtu = device.DefaultMTU
	}

	tunDev, gNet, err := netstack.CreateNetTUN([]netip.Addr{addr}, []netip.Addr{dnsIP}, mtu)
	if err != nil {
		return nil, nil, nil, err
	}

	// WireGuard startup calls are synchronous. Check between stages and
	// close the owner of the TUN before returning on cancellation.
	if err := ctx.Err(); err != nil {
		_ = tunDev.Close()

		return nil, nil, nil, err
	}

	// The Linux route listener requires the concrete default bind.
	wgDev := device.NewDevice(tunDev, conn.NewDefaultBind(), device.NewLogger(cfg.LogLevel, "(fly-ssh) "))

	if err := configureDevice(ctx, wgDev, cfg, endpointAddr); err != nil {
		wgDev.Close()

		return nil, nil, nil, err
	}

	return wgDev, tunDev, gNet, nil
}

func configureDevice(ctx context.Context, wgDev *device.Device, cfg *Config, endpointAddr string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	wgConf := bytes.NewBuffer(nil)
	fmt.Fprintf(wgConf, "private_key=%s\n", cfg.LocalPrivateKey.ToHex())
	fmt.Fprintf(wgConf, "public_key=%s\n", cfg.RemotePublicKey.ToHex())
	if cfg.PresharedKey != nil {
		fmt.Fprintf(wgConf, "preshared_key=%s\n", cfg.PresharedKey.ToHex())
	}
	fmt.Fprintf(wgConf, "endpoint=%s\n", endpointAddr)
	fmt.Fprintf(wgConf, "allowed_ip=%s\n", cfg.RemoteNetwork)
	fmt.Fprintf(wgConf, "persistent_keepalive_interval=%d\n", cfg.KeepAlive)

	if err := wgDev.IpcSetOperation(bufio.NewReader(wgConf)); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Netstack may already have triggered Up via EventUp. Time the
	// explicit call without assuming it performed the socket bind.
	tr := TunnelTraceFromContext(ctx)
	if tr != nil {
		tr.DeviceUp.Start = time.Now()
	}
	upErr := wgDev.Up()
	if tr != nil {
		tr.DeviceUp.Finish(upErr)
	}
	if upErr != nil {
		return upErr
	}

	return ctx.Err()
}

var errTunnelClosed = errors.New("tunnel is closed")

// RebuildError is why a token-mode tunnel died when the WireGuard device
// couldn't be rebuilt around a re-provisioned peer. It's a client-side
// failure, unlike the gateway rejections that otherwise kill tunnels.
type RebuildError struct {
	PeerIP string
	Err    error
}

func (e *RebuildError) Error() string {
	return fmt.Sprintf("rebuilding tunnel around re-provisioned peer %s: %s", e.PeerIP, e.Err)
}

func (e *RebuildError) Unwrap() error { return e.Err }

// netstack returns the current network stack and resolver address.
func (t *Tunnel) netstack() (*netstack.Net, net.IP, error) {
	t.mu.RLock()
	defer t.mu.RUnlock()

	if t.net == nil {
		return nil, nil, errTunnelClosed
	}

	return t.net, t.dnsIP, nil
}

// reprovision rebuilds the WireGuard device around the address and gateway
// key a reconnect got us, keeping the websocket proxy (and its plugboard
// port) in place. Connections through the old device are lost: their
// source address no longer exists.
func (t *Tunnel) reprovision(prov *TokenProvision) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.dev == nil {
		return
	}

	state := *t.State
	applyProvision(&state, state.Peer.Endpointip, prov)
	cfg := tokenTunnelConfig(&state, prov)

	// another gateway: over UDP, that's its own direct IP
	endpointAddr := tokenEndpoint(t.udp, t.wsProxyAddr, prov)

	dev, tunDev, gNet, err := startDevice(context.Background(), cfg, endpointAddr)
	if err != nil {
		t.failLocked(&RebuildError{PeerIP: prov.PeerIP, Err: err})

		return
	}

	old := t.dev
	t.dev, t.tun, t.net, t.dnsIP = dev, tunDev, gNet, cfg.DNS
	t.State, t.Config = &state, cfg
	t.endpointAddr = endpointAddr
	// The replacement starts cold. Keep the handshake limit per tunnel.
	t.probeSuccesses = 0
	t.lastProbeTimeout = time.Time{}

	old.Close()
	t.closeConnsLocked()

	log.Printf("rebuilt tunnel for %s as %s (gateway key %s, sending to %s)", state.Org, prov.PeerIP, prov.GatewayPubkey, endpointAddr)
}

// fail marks a token-mode tunnel as permanently dead and closes it.
func (t *Tunnel) fail(err error) {
	t.mu.Lock()
	t.failLocked(err)
	t.mu.Unlock()

	_ = t.Close()
}

func (t *Tunnel) failLocked(err error) {
	t.doneOnce.Do(func() {
		t.err = err
		close(t.done)
	})
}

// Done is closed once the tunnel is closed, or, for token-mode tunnels,
// once the gateway has rejected it for good; Err says which.
func (t *Tunnel) Done() <-chan struct{} {
	return t.done
}

// Err returns why the tunnel died, or nil if it was closed by its owner.
func (t *Tunnel) Err() error {
	t.mu.RLock()
	defer t.mu.RUnlock()

	return t.err
}

// Ephemeral reports whether the peer was provisioned inline by a token-mode
// gateway (and so isn't registered with the API or in the config file).
func (t *Tunnel) Ephemeral() bool {
	return t.ephemeral
}

// Provision returns what the token gateway last allocated to us (the
// expiry moves every time the token is re-presented), or nil for legacy
// tunnels.
func (t *Tunnel) Provision() *TokenProvision {
	if t.wswg == nil {
		return nil
	}

	return t.wswg.provision()
}

// StateAndConfig returns the tunnel's current WireGuard state and config.
// Token-mode tunnels may change these on reconnect.
func (t *Tunnel) StateAndConfig() (*WireGuardState, *Config) {
	t.mu.RLock()
	defer t.mu.RUnlock()

	return t.State, t.Config
}

// TunnelStatus describes a live tunnel for display: our peer, and where its
// WireGuard goes. Org and Network are the agent's, filled in by it.
type TunnelStatus struct {
	Org     string `json:"org"`
	Network string `json:"network,omitempty"`

	// Token is set for token-mode tunnels, whose peer was provisioned inline
	// by the gateway and isn't registered with the API.
	Token  bool   `json:"token"`
	Name   string `json:"name"`
	Pubkey string `json:"pubkey"`
	PeerIP string `json:"peer_ip"`

	// Endpoint is where the tunnel's WireGuard goes: ip:port over UDP, or
	// wss://host when it's relayed over a websocket.
	Endpoint string `json:"endpoint"`
}

// Status describes the tunnel as it is now. A token-mode tunnel's peer and
// endpoint change when a reconnect lands on another gateway.
func (t *Tunnel) Status() TunnelStatus {
	t.mu.RLock()
	defer t.mu.RUnlock()

	st := TunnelStatus{
		Token:    t.ephemeral,
		Endpoint: t.endpointAddr,
	}

	if t.State != nil {
		st.Name = t.State.Name
		st.Pubkey = t.State.LocalPublic
		st.PeerIP = t.State.Peer.Peerip
	}

	// The device sends to the local websocket proxy; what's interesting is
	// the gateway on the other end of the websocket.
	switch {
	case t.ephemeral && t.endpointAddr == t.wsProxyAddr:
		if ep := t.wswg.connectedEndpoint(); ep != "" {
			st.Endpoint = "wss://" + ep
		}
	case !t.ephemeral && t.wscancel != nil && t.State != nil:
		st.Endpoint = "wss://" + t.State.Peer.Endpointip
	}

	return st
}

func (t *Tunnel) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.wscancel != nil {
		t.wscancel()
		t.wscancel = nil
	}

	if t.dev != nil {
		t.dev.Close()
	}
	t.closeConnsLocked()

	t.dev, t.net, t.tun = nil, nil, nil

	t.doneOnce.Do(func() { close(t.done) })

	return nil
}

func (t *Tunnel) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	gNet, _, err := t.netstack()
	if err != nil {
		return nil, err
	}

	c, err := gNet.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	// the netstack was replaced or closed while we dialed: this
	// connection's source address is already gone
	if t.net != gNet {
		_ = c.Close()

		if t.net == nil {
			return nil, errTunnelClosed
		}

		return nil, errTunnelReplaced
	}

	tc := &tunnelConn{Conn: c, t: t}
	t.conns[tc] = struct{}{}

	return tc, nil
}

var errTunnelReplaced = errors.New("tunnel was rebuilt with a new address")

// closeConnsLocked closes every connection dialed through the current
// netstack. Callers must hold t.mu.
func (t *Tunnel) closeConnsLocked() {
	if len(t.conns) > 0 {
		log.Printf("closing %d connections through the old netstack", len(t.conns))
	}

	for tc := range t.conns {
		_ = tc.Conn.Close()
	}

	clear(t.conns)
}

// tunnelConn is a connection dialed through a Tunnel; it forgets itself
// when closed.
type tunnelConn struct {
	net.Conn
	t *Tunnel
}

func (c *tunnelConn) Close() error {
	c.t.mu.Lock()
	delete(c.t.conns, c)
	c.t.mu.Unlock()

	return c.Conn.Close()
}

func (t *Tunnel) Resolver() *net.Resolver {
	return t.resolv
}

func (t *Tunnel) LookupTXT(ctx context.Context, name string) ([]string, error) {
	var m dns.Msg
	_ = m.SetQuestion(dns.Fqdn(name), dns.TypeTXT)

	gNet, dnsIP, err := t.netstack()
	if err != nil {
		return nil, err
	}
	r, err := t.queryDNS(ctx, &m, gNet, dnsIP, nil)
	if err != nil {
		return nil, err
	}

	results := make([]string, 0, len(r.Answer))

	for _, a := range r.Answer {
		txt := a.(*dns.TXT)

		results = append(results, txt.Txt...)
	}

	return results, nil
}

func (t *Tunnel) ListenPing() (*netstack.PingConn, error) {
	t.mu.RLock()
	gNet, cfg := t.net, t.Config
	t.mu.RUnlock()

	if gNet == nil {
		return nil, errTunnelClosed
	}

	laddr, ok := netip.AddrFromSlice(cfg.LocalNetwork.IP)

	if !ok {
		return nil, fmt.Errorf("could not generate local network addr from IP %s: ", cfg.LocalNetwork.IP)
	}

	raddr := netip.IPv6Unspecified()

	conn, err := gNet.DialPingAddr(laddr, raddr)
	if err != nil {
		return nil, fmt.Errorf("ping listener: %w", err)
	}

	return conn, nil
}

// RecordTunnelTrace identifies a tunnel across agent requests, even when the
// command that established it has already finished. Direct UDP handshakes
// carry no traceparent, so correlate their peer by the public key digest.
func (t *Tunnel) RecordTunnelTrace(ctx context.Context, reused bool) {
	tr := TunnelTraceFromContext(ctx)
	if tr == nil {
		return
	}
	t.mu.RLock()
	defer t.mu.RUnlock()

	t.recordTunnelTraceLocked(tr, reused)
}

func (t *Tunnel) recordTunnelTraceLocked(tr *TunnelTrace, reused bool) {
	tr.TunnelID, tr.Token, tr.Reused = t.traceID, t.ephemeral, reused
	tr.WebSocket = t.wscancel != nil && (!t.ephemeral || t.endpointAddr == t.wsProxyAddr)
	var key PublicKey
	if t.State != nil && key.UnmarshalText([]byte(t.State.LocalPublic)) == nil {
		hash := sha256.Sum256(key[:])
		copy(tr.PeerID[:], hash[:])
	}
}

// Probe checks the agent's API route. WaitForTunnel already retries once.
// Wait for that next probe before sending anything, so a client that gave
// up after the first timeout doesn't start a recovery on its own.
func (t *Tunnel) Probe(parent context.Context) ([]net.IP, error) {
	ctx, cancel := context.WithTimeoutCause(parent, 5*time.Second, fmt.Errorf("probing WireGuard tunnel: %w", context.DeadlineExceeded))
	defer cancel()

	tr := TunnelTraceFromContext(ctx)
	attempt, retried := t.beginProbe(ctx)
	if attempt.net == nil {
		return nil, errTunnelClosed
	}
	if tr != nil {
		tr.HandshakeRetry = retried
	}
	results, err := t.lookupAAAA(ctx, "_api.internal", attempt.net, attempt.dnsIP, tr)
	// The socket deadline can fire before the parent's timer runs.
	deadline, bounded := parent.Deadline()
	callerActive := parent.Err() == nil && (!bounded || time.Now().Before(deadline))

	t.finishProbe(attempt, err, callerActive)

	if retried {
		log.Printf("WireGuard probe after expiring session keys: success=%t", err == nil)
	}

	return results, err
}

// A reconnect can replace the device between starting a probe and
// dialing DNS. Use the same netstack for the lookup and its bookkeeping.
type probeAttempt struct {
	net       *netstack.Net
	dnsIP     net.IP
	successes uint64
}

// A success supersedes any outstanding timeout, including a probe that
// started earlier but hasn't returned yet. Success and the next probe can
// share a clock tick on Windows, so count successes instead of comparing times.
func (t *Tunnel) finishProbe(attempt probeAttempt, err error, callerActive bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.net != attempt.net {
		return
	}

	switch {
	case err == nil:
		t.probeSuccesses++
		t.lastProbeTimeout = time.Time{}
	case callerActive && isTimeout(err) && attempt.successes == t.probeSuccesses:
		t.lastProbeTimeout = time.Now()
	}
}

// A gateway can forget a session before our keys expire. Only force a
// handshake when there are no open client streams. The resolver alone
// could be unreachable while other connections are still working.
func (t *Tunnel) beginProbe(ctx context.Context) (probeAttempt, bool) {
	const gap = 30 * time.Second

	t.mu.Lock()
	defer t.mu.Unlock()

	if tr := TunnelTraceFromContext(ctx); tr != nil {
		t.recordTunnelTraceLocked(tr, true)
	}
	attempt := probeAttempt{net: t.net, dnsIP: t.dnsIP, successes: t.probeSuccesses}
	if t.dev == nil || len(t.conns) != 0 || ctx.Err() != nil {
		return attempt, false
	}
	if t.probeSuccesses == 0 || t.lastProbeTimeout.IsZero() {
		return attempt, false
	}
	if time.Since(t.lastProbeTimeout) >= gap || time.Since(t.lastProbeHandshake) < gap {
		return attempt, false
	}

	peer := t.dev.LookupPeer(device.NoisePublicKey(t.Config.RemotePublicKey))
	if peer == nil {
		return attempt, false
	}
	t.lastProbeHandshake = time.Now()
	// The next outgoing packet (normally this probe) triggers WireGuard's
	// own handshake and retry timers. No socket I/O under the tunnel lock.
	peer.ExpireCurrentKeypairs()

	return attempt, true
}

func (t *Tunnel) LookupAAAA(ctx context.Context, name string) ([]net.IP, error) {
	gNet, dnsIP, err := t.netstack()
	if err != nil {
		return nil, err
	}
	return t.lookupAAAA(ctx, name, gNet, dnsIP, nil)
}

func (t *Tunnel) lookupAAAA(ctx context.Context, name string, gNet *netstack.Net, dnsIP net.IP, tr *TunnelTrace) ([]net.IP, error) {
	var m dns.Msg
	_ = m.SetQuestion(dns.Fqdn(name), dns.TypeAAAA)

	if tr != nil {
		// Private EDNS0 option understood by the internal resolver. Ordinary
		// lookups never carry trace data, even for the same name.
		m.SetEdns0(1232, false)
		m.IsEdns0().Option = []dns.EDNS0{&dns.EDNS0_LOCAL{Code: 65001, Data: []byte(tr.parent)}}
	}
	r, err := t.queryDNS(ctx, &m, gNet, dnsIP, tr)
	if err != nil {
		return nil, err
	}

	results := make([]net.IP, 0, len(r.Answer))

	for _, a := range r.Answer {
		ip := a.(*dns.AAAA).AAAA
		results = append(results, ip)
	}

	return results, nil
}

func (t *Tunnel) queryDNS(ctx context.Context, msg *dns.Msg, gNet *netstack.Net, dnsIP net.IP, tr *TunnelTrace) (*dns.Msg, error) {
	client := dns.Client{
		Net: "tcp",
		Dialer: &net.Dialer{
			Resolver: t.resolv,
		},
	}

	if tr != nil {
		tr.DNSDial.Start = time.Now()
	}
	c, err := gNet.DialContext(ctx, "tcp", net.JoinHostPort(dnsIP.String(), "53"))
	if tr != nil {
		tr.DNSDial.Finish(err)
		if err != nil {
			// Only inspect the device if this is still the stack we dialed.
			t.mu.RLock()
			if t.net == gNet && t.dev != nil {
				var last handshakeTime
				if t.dev.IpcGetOperation(&last) == nil {
					tr.LastHandshake = last.seconds
				}
			}
			t.mu.RUnlock()
		}
	}
	if err != nil {
		return nil, err
	}

	// ExchangeWithConnContext applies the deadline but doesn't interrupt
	// a blocked read on early cancellation. This connection is per query.
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	if tr != nil {
		tr.DNSExchange.Start = time.Now()
	}
	r, _, err := client.ExchangeWithConnContext(ctx, msg, &dns.Conn{Conn: c})
	if tr != nil {
		tr.DNSExchange.Finish(err)
	}
	if stop() {
		_ = c.Close()
	} else if err != nil {
		return nil, ctx.Err()
	}

	return r, err
}
