package wg

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

func ConnectWS(ctx context.Context, state *WireGuardState) (*Tunnel, error) {
	return doConnect(ctx, state, true)
}

func read(r io.Reader, rbuf []byte) ([]byte, error) {
	var lbuf [4]byte
	if _, err := io.ReadFull(r, lbuf[:]); err != nil {
		return nil, err
	}

	plen := binary.BigEndian.Uint32(lbuf[:])
	if plen >= uint32(len(rbuf)) {
		rbuf = make([]byte, plen)
	}

	if _, err := io.ReadFull(r, rbuf[:plen]); err != nil {
		return nil, err
	}

	return rbuf[:plen], nil
}

type WsWgProxy struct {
	wsConn       net.Conn
	plugConn     *net.UDPConn
	lastPlugAddr net.Addr
	lock         sync.RWMutex
	wrlock       sync.Mutex
	atime        time.Time
	reset        chan net.Conn

	// replaced is closed when Connect installs a new connection, waking
	// every relay waiting on errors from the previous connection.
	replaced chan struct{}

	// token-authenticated mode: instead of the legacy magic, each
	// (re-)connection authenticates with a macaroon and the gateway
	// provisions our peer inline
	auth *TokenAuth
	prov *TokenProvision

	// refreshAt is when to reconnect next to extend the gateway session
	// with a refreshed token; zero when there's nothing to extend.
	refreshAt time.Time

	// sameTokenTriedFor is the session expiry for which the unchanged
	// token has already been re-presented, so it's tried once per window.
	sameTokenTriedFor time.Time

	// onReprovision fires (from Connect, with lock held) when a reconnect
	// landed us on a different peer address or gateway key, so the owner
	// can rebuild the WireGuard device around the new addresses. onFatal
	// fires when the gateway rejects us for good. Neither may call back
	// into the proxy.
	onReprovision func(*TokenProvision)
	onFatal       func(error)

	// refreshReplies carries the gateway's answers to in-band refreshes
	// from the relay loop to the reconnect loop that sent them.
	refreshReplies chan refreshReply

	// connectedTo is the endpoint the current websocket was dialed at: the
	// anycast name, or the gateway's direct IP after a reconnect there.
	// Atomic so status reads don't wait on a reconnect, which holds lock
	// while it dials.
	connectedTo atomic.Pointer[string]
}

// refreshReply is a gateway's answer to an in-band refresh, with the
// connection it arrived on.
type refreshReply struct {
	conn net.Conn
	res  tokenResult
}

// pendingRefresh is an in-band refresh awaiting its answer.
type pendingRefresh struct {
	conn  net.Conn
	token string
	sent  time.Time
}

var (
	// reconnectInterval paces reconnection attempts after a websocket
	// drops. A variable so tests don't have to wait.
	reconnectInterval = 5 * time.Second

	// tokenRefreshMargin is how long before the gateway's expiry a
	// token-mode proxy reconnects to present a refreshed token. The agent
	// refreshes discharges between two and one minutes ahead of their
	// expiry, so by 45s out a fresh token is normally in hand. Re-presenting
	// the same pubkey keeps the peer address; only the session's expiry
	// moves, so nothing else changes.
	tokenRefreshMargin = 45 * time.Second

	// tokenRefreshRetry floors the time between refresh attempts when the
	// token hasn't actually been refreshed yet.
	tokenRefreshRetry = 15 * time.Second
)

const wsBinarySubprotocol = "wswg-binary"

// dialWebsocket dials the gateway's wswg endpoint and wraps it as a
// net.Conn bound to lifetimeCtx. A non-empty authorization goes out as the
// upgrade request's Authorization header. A non-empty serverName is the name
// TLS verifies the gateway's certificate against, for when endpoint is an IP.
// A variable so tests can point it at a plain-text local server.
var dialWebsocket = dialGatewayWebsocket

func dialGatewayWebsocket(dialCtx, lifetimeCtx context.Context, endpoint, serverName string, verifyTLS bool, authorization string) (net.Conn, error) {
	rurl := websocketURL(endpoint)

	log.Printf("(re-)connecting to %s", rurl)

	header := http.Header{
		"Origin": []string{rurl},
	}
	var subprotocols []string
	if authorization != "" {
		header.Set("Authorization", authorization)
		subprotocols = []string{wsBinarySubprotocol}
	}

	tr := TunnelTraceFromContext(dialCtx)
	if tr != nil {
		header.Set("traceparent", tr.parent)
		tr.Upgrade.Start = time.Now()
	}
	client := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			// Legacy gateways serve a self-signed cert; the tunnel traffic is
			// WG-encrypted anyway. Token gateways have a real cert for their
			// hostname and we hand them a macaroon, so verify those.
			TLSClientConfig: &tls.Config{ // skipcq: GO-S1020
				InsecureSkipVerify: !verifyTLS, // skipcq: GSC-G402
				ServerName:         serverName,
			},
		},
	}
	ws, response, err := websocket.Dial(dialCtx, rurl, &websocket.DialOptions{ // nolint: bodyclose
		HTTPClient:   client,
		HTTPHeader:   header,
		Subprotocols: subprotocols,
	})
	if tr != nil {
		tr.Upgrade.Finish(err)
	}
	if err != nil {
		// net/http can continue dialing after a canceled request. This
		// transport serves one upgrade, so no later request can use that dial.
		client.CloseIdleConnections()
		if response != nil {
			err = &handshakeError{cause: err, status: response.StatusCode}
		}
		return nil, fmt.Errorf("websocket: %w", err)
	}

	if authorization == "" {
		return websocket.NetConn(lifetimeCtx, ws, websocket.MessageText), nil
	}

	// Older x/net/websocket gateways echo the offered subprotocol but send
	// text. The token gateway speaks first, so use its actual hello opcode.
	ws.SetReadLimit(maxControlFrame + 4)
	start := time.Now()
	helloCtx, cancel := context.WithDeadlineCause(dialCtx, start.Add(tokenHelloTimeout), ErrNoHello)
	stop := context.AfterFunc(lifetimeCtx, cancel)
	defer stop()
	defer cancel()
	typ, first, err := ws.Read(helloCtx)
	if tr != nil {
		tr.GatewayHello.Start = start
		tr.GatewayHello.Finish(err)
	}
	if err != nil {
		_ = ws.CloseNow()
		if cause := context.Cause(helloCtx); cause != nil {
			return nil, cause
		}
		return nil, fmt.Errorf("read gateway hello: %w", err)
	}

	conn := websocket.NetConn(lifetimeCtx, ws, typ)

	return &gatewayHelloConn{Conn: conn, first: first, exchangeStart: start}, nil
}

// gatewayHelloConn carries the bytes consumed when choosing the framing.
// Only tokenExchange consumes them, before the connection is shared.
type gatewayHelloConn struct {
	net.Conn
	first         []byte
	exchangeStart time.Time
}

func (c *gatewayHelloConn) Read(p []byte) (int, error) {
	if len(c.first) != 0 {
		n := copy(p, c.first)
		c.first = c.first[n:]
		if len(c.first) == 0 {
			c.first = nil
		}

		return n, nil
	}

	return c.Conn.Read(p)
}

// websocketURL builds the gateway's wswg URL; endpoint is a hostname, or
// host:port for gateways not on 443.
func websocketURL(endpoint string) string {
	host := endpoint
	if _, _, err := net.SplitHostPort(endpoint); err != nil {
		host = net.JoinHostPort(endpoint, "443")
	}

	return (&url.URL{
		Scheme: "wss",
		Host:   host,
		Path:   "/",
	}).String()
}

// this is gross, but, keep the rest of the WireGuard code in
// flyctl oblivious to the fact that we're potentially proxying
// it over tcp.

func NewWsWgProxy() (*WsWgProxy, error) {
	laddr := net.UDPAddr{
		IP:   net.ParseIP("127.0.0.1"),
		Port: 0,
	}

	l, err := net.ListenUDP("udp", &laddr)
	if err != nil {
		return nil, fmt.Errorf("start wswg: %w", err)
	}

	return &WsWgProxy{
		atime:    time.Now(),
		plugConn: l,
		reset:    make(chan net.Conn),
		replaced: make(chan struct{}),

		refreshReplies: make(chan refreshReply, 1),
	}, nil
}

func (wswg *WsWgProxy) touch() {
	wswg.lock.Lock()
	wswg.atime = time.Now()
	wswg.lock.Unlock()
}

func (wswg *WsWgProxy) lastIo() time.Duration {
	wswg.lock.RLock()
	s := time.Since(wswg.atime)
	wswg.lock.RUnlock()

	return s
}

func (wswg *WsWgProxy) resetConn(ctx context.Context, c net.Conn, err error) {
	wswg.lock.RLock()
	cur := wswg.wsConn
	replaced := wswg.replaced
	wswg.lock.RUnlock()

	if cur != c || ctx.Err() != nil {
		return
	}

	select {
	case wswg.reset <- c:
		log.Printf("resetting connection due to error: %s", err)
	case <-replaced:
		return
	case <-ctx.Done():
		return
	}

	// The connection owner paces and retries reconnects. Do not spin on
	// the failed socket or delay use of its replacement with a relay timer.
	select {
	case <-replaced:
	case <-ctx.Done():
	}
}

func (wswg *WsWgProxy) Port() (int, error) {
	bindAddr := wswg.plugConn.LocalAddr()
	udpBindAddr, ok := bindAddr.(*net.UDPAddr)
	if !ok {
		return 0, fmt.Errorf("plugboard: can't recover UDP port")
	}

	log.Printf("returning port: %d", udpBindAddr.Port)

	return udpBindAddr.Port, nil
}

func (wswg *WsWgProxy) Connect(dialCtx, lifetimeCtx context.Context, endpoint string) error {
	if wswg.auth != nil {
		return wswg.connect(dialCtx, lifetimeCtx, endpoint, "")
	}

	return connectLegacyGateway(dialCtx, endpoint, func(ctx context.Context) error {
		return wswg.connect(ctx, lifetimeCtx, endpoint, "")
	})
}

// Let the HTTP dialer resolve the gateway so it can use a proxy or try
// multiple addresses. Only initial legacy setup comes here. Reconnects
// already have their own retry loop.
func connectLegacyGateway(ctx context.Context, endpoint string, connect func(context.Context) error) error {
	// net/http can finish a dial after a canceled request has returned.
	// Take a snapshot for the agent instead of updating its reply from a hook.
	var mu sync.Mutex
	var lookup TracePhase
	var lookupErr error
	var connected bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		DNSStart: func(info httptrace.DNSStartInfo) {
			mu.Lock()
			defer mu.Unlock()
			if !connected && info.Host == endpoint && lookup.Start.IsZero() {
				lookup.Start = time.Now()
			}
		},
		DNSDone: func(info httptrace.DNSDoneInfo) {
			mu.Lock()
			defer mu.Unlock()
			if !connected && !lookup.Start.IsZero() {
				lookup.Finish(info.Err)
				lookupErr = info.Err
			}
		},
		GotConn: func(httptrace.GotConnInfo) {
			mu.Lock()
			connected = true
			mu.Unlock()
		},
	})
	if tr := TunnelTraceFromContext(ctx); tr != nil {
		defer func() {
			mu.Lock()
			defer mu.Unlock()
			tr.EndpointLookup = lookup
			if lookupErr != nil {
				tr.EndpointFailure = endpointLookupFailure(lookupErr, true)
			}
		}()
	}

	err := connect(ctx)
	// Require the exact lookup failure from a direct dial, before any
	// connection. A proxy failure or a redirect must not replay the upgrade.
	op, ok := errors.AsType[*net.OpError](err)
	if !ok || op.Op != "dial" || op.Net != "tcp" || op.Addr != nil {
		return err
	}
	mu.Lock()
	cause, gotConn := lookupErr, connected
	mu.Unlock()
	dns, ok := errors.AsType[*net.DNSError](cause)
	if gotConn || !ok || dns.Name != endpoint || dns.IsNotFound || dns.IsTimeout || !dns.IsTemporary || !errors.Is(err, dns) {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// A resolver may cache SERVFAIL for a second.
	const delay = 1100 * time.Millisecond
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= delay {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(delay):
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// The agent holds the tunnel lock and the command may have no deadline.
	retry, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()

	return connect(retry)
}

// directDialTimeout bounds a reconnect to the gateway's direct IP, so a
// gateway that's gone doesn't hold up the fallback to the anycast endpoint.
var directDialTimeout = 10 * time.Second

// reconnect re-establishes the websocket after a drop. A token gateway that
// gave us its direct IP is tried there first: the anycast endpoint may land
// us on another gateway, which allocates a new peer address and so breaks
// every connection through the tunnel. If the direct IP doesn't work, fall
// back to the anycast endpoint and accept whatever gateway it picks.
func (wswg *WsWgProxy) reconnect(ctx context.Context, endpoint string) error {
	if wswg.prov != nil && wswg.prov.Direct != "" {
		direct := net.JoinHostPort(wswg.prov.Direct, "443")

		// TLS verifies the gateway's name, not the IP we dial
		serverName := endpoint
		if host, _, err := net.SplitHostPort(endpoint); err == nil {
			serverName = host
		}

		log.Printf("reconnecting to gateway directly at %s (tls name %s)", direct, serverName)

		dialCtx, cancel := context.WithTimeout(ctx, directDialTimeout)
		err := wswg.connect(dialCtx, ctx, direct, serverName)
		cancel()

		if err == nil {
			log.Printf("reconnected to gateway directly at %s", direct)

			return nil
		}

		// a gateway that rejected our token won't take it via anycast either
		if permanentTokenFailure(err) {
			return err
		}

		log.Printf("reconnect to gateway at %s failed (%s); falling back to %s", direct, err, endpoint)
	}

	log.Printf("reconnecting to gateway via %s", endpoint)

	return wswg.connect(ctx, ctx, endpoint, "")
}

// connect dials endpoint and performs the token exchange (or legacy magic),
// installing the result as the current connection. serverName, if set, is
// what TLS verifies the gateway's certificate against.
func (wswg *WsWgProxy) connect(dialCtx, lifetimeCtx context.Context, endpoint, serverName string) error {
	// one token per connection attempt: the same one goes in the upgrade
	// request's Authorization header and the auth packet
	token := wswg.auth.currentToken()
	if wswg.auth != nil && token == "" {
		if wswg.onFatal != nil {
			wswg.onFatal(ErrNoToken)
		}

		return fmt.Errorf("token exchange: %w", ErrNoToken)
	}

	wsConn, err := dialWebsocket(dialCtx, lifetimeCtx, endpoint, serverName, wswg.auth != nil, token)
	if err != nil {
		return err
	}

	var reprovisioned *TokenProvision
	tr := TunnelTraceFromContext(dialCtx)

	if wswg.auth != nil {
		// The established tunnel belongs to lifetimeCtx. During authentication
		// a canceled dial must also interrupt a blocked read or write.
		stop := context.AfterFunc(dialCtx, func() { _ = wsConn.Close() })
		if tr != nil {
			tr.GatewayAuth.Start = time.Now()
		}
		prov, err := tokenExchange(wsConn, wswg.auth, token)
		if !stop() || dialCtx.Err() != nil {
			err = context.Cause(dialCtx)
		}
		if tr != nil {
			tr.GatewayAuth.Finish(err)
		}
		if err != nil {
			_ = wsConn.Close()

			if permanentTokenFailure(err) && wswg.onFatal != nil {
				wswg.onFatal(err)
			}

			return fmt.Errorf("token exchange: %w", err)
		}

		if wswg.prov != nil && !wswg.prov.same(prov) {
			// Anycast: the reconnect landed on another edge, which has its
			// own key and allocated us a fresh address. Frames from the new
			// peer must not be relayed to the old device, which the owner is
			// about to replace.
			log.Printf("gateway re-provisioned our peer (%s -> %s, direct %q, preshared key: %t)", wswg.prov.PeerIP, prov.PeerIP, prov.Direct, prov.PresharedKey != "")

			reprovisioned = prov
			wswg.lastPlugAddr = nil
		} else if wswg.prov != nil {
			log.Printf("gateway session re-authenticated: peer %s, direct %q, expires %s", prov.PeerIP, prov.Direct, prov.ExpiresAt.Format(time.RFC3339))
		} else {
			log.Printf("gateway provisioned peer %s, direct %q, preshared key: %t, expires %s", prov.PeerIP, prov.Direct, prov.PresharedKey != "", prov.ExpiresAt.Format(time.RFC3339))
		}
		wswg.prov = prov
		wswg.scheduleRefresh(prov)
	} else {
		var magic [4]byte
		binary.BigEndian.PutUint32(magic[:], 0x2FACED77)

		if tr != nil {
			tr.GatewayInit.Start = time.Now()
		}
		_, err = wsConn.Write(magic[:])
		if tr != nil {
			tr.GatewayInit.Finish(err)
		}
		if err != nil {
			_ = wsConn.Close()

			return fmt.Errorf("write websocket magic: %w", err)
		}
	}

	if wswg.wsConn != nil {
		_ = wswg.wsConn.Close()
	}
	wswg.wsConn = wsConn
	wswg.connectedTo.Store(&endpoint)
	close(wswg.replaced)
	wswg.replaced = make(chan struct{})

	if reprovisioned != nil && wswg.onReprovision != nil {
		wswg.onReprovision(reprovisioned)
	}

	return nil
}

// permanentTokenFailure reports whether reconnecting with the same
// credentials can't help: the gateway rejected the token or request for
// good, there's no token to present at all, or the gateway speaks
// something we can't use.
func permanentTokenFailure(err error) bool {
	var gwErr *GatewayError

	return (errors.As(err, &gwErr) && gwErr.Permanent()) ||
		errors.Is(err, ErrNoToken) ||
		errors.Is(err, ErrMalformedReply)
}

// close releases the proxy's sockets; for a proxy that was never started.
func (wswg *WsWgProxy) close() {
	if wswg.wsConn != nil {
		_ = wswg.wsConn.Close()
	}
	_ = wswg.plugConn.Close()
}

// scheduleRefresh arranges to re-present our token before the gateway's
// session expiry, so a refreshed token extends the session instead of the
// gateway tearing the peer down.
func (wswg *WsWgProxy) scheduleRefresh(prov *TokenProvision) {
	remaining := time.Until(prov.ExpiresAt)
	if remaining <= 0 {
		wswg.refreshAt = time.Time{}

		return
	}

	margin := tokenRefreshMargin
	if remaining < 2*margin {
		margin = remaining / 2
	}

	wswg.refreshAt = prov.ExpiresAt.Add(-margin)
	if floor := time.Now().Add(tokenRefreshRetry); wswg.refreshAt.Before(floor) {
		wswg.refreshAt = floor
	}
}

// connectedEndpoint returns the endpoint the current websocket was dialed at
func (wswg *WsWgProxy) connectedEndpoint() string {
	if p := wswg.connectedTo.Load(); p != nil {
		return *p
	}

	return ""
}

// provision returns the latest gateway answer.
func (wswg *WsWgProxy) provision() *TokenProvision {
	wswg.lock.RLock()
	defer wswg.lock.RUnlock()

	return wswg.prov
}

// setCallbacks installs the token-mode lifecycle hooks; see the field docs.
func (wswg *WsWgProxy) setCallbacks(onReprovision func(*TokenProvision), onFatal func(error)) {
	wswg.lock.Lock()
	defer wswg.lock.Unlock()

	wswg.onReprovision = onReprovision
	wswg.onFatal = onFatal
}

// sendRefresh presents token on the current connection, returning what to
// match the gateway's answer against.
func (wswg *WsWgProxy) sendRefresh(token string) (pendingRefresh, error) {
	frame, err := jsonFrame(&tokenRefresh{Version: tokenProtoVersion, Type: "refresh", Token: token})
	if err != nil {
		return pendingRefresh{}, err
	}

	wswg.lock.RLock()
	c := wswg.wsConn
	wswg.lock.RUnlock()

	if err := wswg.wsWrite(c, frame); err != nil {
		return pendingRefresh{}, err
	}

	return pendingRefresh{conn: c, token: token, sent: time.Now()}, nil
}

// controlFrame hands a control packet from the gateway to the reconnect
// loop. Once a session is up, the only ones a gateway sends are answers to
// in-band refreshes.
func (wswg *WsWgProxy) controlFrame(c net.Conn, pkt []byte) {
	var res tokenResult
	if err := json.Unmarshal(pkt, &res); err != nil {
		log.Printf("ignoring malformed control packet from gateway: %s", err)

		return
	}

	select {
	case wswg.refreshReplies <- refreshReply{conn: c, res: res}:
	default:
		log.Printf("ignoring unexpected %q control packet from gateway", res.Type)
	}
}

// refreshAnswered applies the gateway's answer to an in-band refresh. It
// returns true when the answer calls for a reconnect.
func (wswg *WsWgProxy) refreshAnswered(token string, res tokenResult) (reconnect bool) {
	wswg.lock.Lock()
	defer wswg.lock.Unlock()

	if res.Type == "refreshed" {
		prov := *wswg.prov
		prov.ExpiresAt = time.Unix(res.ExpiresAt, 0)
		prov.token = token
		wswg.prov = &prov
		wswg.scheduleRefresh(&prov)

		log.Printf("gateway session refreshed in band: peer %s, expires %s", prov.PeerIP, prov.ExpiresAt.Format(time.RFC3339))

		return false
	}

	gwErr := &GatewayError{Code: res.Code, Message: res.Error}
	if res.Type == "error" && gwErr.Permanent() {
		// a full exchange gets the definitive verdict, and kills the tunnel
		// if it stands
		log.Printf("in-band refresh rejected (%s); reconnecting", gwErr)

		return true
	}

	// the session is still good until it expires: try again in band
	// rather than risk landing on another gateway
	log.Printf("in-band refresh failed (%s %s: %s); retrying", res.Type, res.Code, res.Error)
	wswg.scheduleRefresh(wswg.prov)

	return false
}

func isTimeout(e error) bool {
	var err net.Error
	if errors.As(e, &err) && err.Timeout() {
		return true
	}
	// WireGuard's netstack wraps an expired dial in a net.OpError whose
	// inner error is plain text, so net.OpError.Timeout reports false.
	var opErr *net.OpError

	return errors.As(e, &opErr) && opErr.Op == "dial" && opErr.Err != nil && opErr.Err.Error() == "i/o timeout"
}

func (wswg *WsWgProxy) wsWrite(c net.Conn, b []byte) error {
	wswg.wrlock.Lock()
	defer wswg.wrlock.Unlock()

	_, err := c.Write(b)

	return err
}

func (wswg *WsWgProxy) ws2wg(ctx context.Context) {
	pbuf := make([]byte, 2000)

	for ctx.Err() == nil {
		wswg.lock.RLock()
		c := wswg.wsConn
		wswg.lock.RUnlock()

		pkt, err := read(c, pbuf)
		if err != nil {
			wswg.resetConn(ctx, c, err)

			continue
		}

		wswg.touch()

		if wswg.auth != nil && isControlFrame(pkt) {
			wswg.controlFrame(c, pkt)

			continue
		}

		wswg.lock.RLock()
		addr := wswg.lastPlugAddr
		wswg.lock.RUnlock()

		// On token gateways the kernel peer exists (and sends keepalives)
		// before our wg device has spoken, so frames can arrive before we
		// know where to deliver them. Drop them; wg retransmits handshakes.
		if addr == nil {
			continue
		}

		if _, err = wswg.plugConn.WriteTo(pkt, addr); err != nil {
			wswg.resetConn(ctx, c, err)
		}
	}
}

func (wswg *WsWgProxy) wg2ws(ctx context.Context) {
	var buf [2000]byte

	for ctx.Err() == nil {
		wswg.plugConn.SetReadDeadline(time.Now().Add(5 * time.Second))
		n, a, err := wswg.plugConn.ReadFrom(buf[4:])
		if err != nil {
			if isTimeout(err) {
				continue
			}

			// resetting won't do anything here
			log.Printf("error reading from udp plugboard: %s", err)
		}
		binary.BigEndian.PutUint32(buf[:], uint32(n))

		wswg.lock.Lock()
		wswg.lastPlugAddr = a
		c := wswg.wsConn
		wswg.lock.Unlock()

		if err = wswg.wsWrite(c, buf[:n+4]); err != nil {
			wswg.resetConn(ctx, c, err)
		}

		wswg.touch()
	}
}

func websocketConnect(dialCtx, lifetimeCtx context.Context, endpoint string) (int, error) {
	wswg, err := websocketConnectAuth(dialCtx, lifetimeCtx, endpoint, nil)
	if err != nil {
		return 0, err
	}

	wswg.start(lifetimeCtx, endpoint)

	return wswg.Port()
}

// websocketConnectAuth dials the gateway once, with optional token
// authentication (a non-nil auth makes every (re-)connection perform the
// token exchange; wswg.prov holds the latest provision). Nothing runs yet:
// the caller inspects the proxy, installs callbacks, and then calls start.
func websocketConnectAuth(dialCtx, lifetimeCtx context.Context, endpoint string, auth *TokenAuth) (*WsWgProxy, error) {
	tr := TunnelTraceFromContext(dialCtx)
	if tr != nil {
		tr.ProxyListen.Start = time.Now()
	}
	wswg, err := NewWsWgProxy()
	if tr != nil {
		tr.ProxyListen.Finish(err)
	}
	if err != nil {
		return nil, err
	}
	wswg.auth = auth

	if err = wswg.Connect(dialCtx, lifetimeCtx, endpoint); err != nil {
		wswg.plugConn.Close()

		return nil, err
	}

	return wswg, nil
}

// start runs the relay, reconnect and keepalive loops until lifetimeCtx is
// canceled.
func (wswg *WsWgProxy) start(lifetimeCtx context.Context, endpoint string) {
	go func() {
		defer wswg.wsConn.Close()   // skipcq: GO-S2307
		defer wswg.plugConn.Close() // skipcq: GO-S2307

		c := make(chan os.Signal, 1)
		signalChannel(c)

		tick := time.NewTicker(reconnectInterval)
		defer tick.Stop()

		reconnectAt := time.Time{}
		resetPending := false

		var pending pendingRefresh

		for {
			select {
			case <-tick.C:
				now := time.Now()

				if pending.conn != nil && now.Sub(pending.sent) > tokenExchangeTimeout {
					log.Printf("no answer to in-band refresh within %s; retrying", tokenExchangeTimeout)

					pending = pendingRefresh{}

					wswg.lock.Lock()
					wswg.scheduleRefresh(wswg.prov)
					wswg.lock.Unlock()
				}

				wswg.lock.RLock()
				refreshAt, prov := wswg.refreshAt, wswg.prov
				wswg.lock.RUnlock()

				if !refreshAt.IsZero() && refreshAt.Before(now) && reconnectAt.IsZero() && pending.conn == nil {
					wswg.lock.Lock()
					token := wswg.auth.currentToken()
					sameToken := token == prov.token
					triedAlready := sameToken && wswg.sameTokenTriedFor.Equal(prov.ExpiresAt)
					if triedAlready {
						// The unchanged token already got us this expiry:
						// it's the token's own limit. Wait for a new one.
						wswg.refreshAt = now.Add(tokenRefreshRetry)
					} else if sameToken {
						// The expiry may be the gateway's session cap rather
						// than the token's: re-presenting the same token
						// then extends it. Try once per window.
						wswg.sameTokenTriedFor = prov.ExpiresAt
					}
					wswg.lock.Unlock()

					if !triedAlready {
						log.Printf("re-presenting token to extend gateway session (expires %s)", prov.ExpiresAt.Format(time.RFC3339))

						if token != "" {
							var err error
							if pending, err = wswg.sendRefresh(token); err != nil {
								log.Printf("in-band refresh: %s", err)

								reconnectAt = now
							}
						} else {
							reconnectAt = now
						}
					}
				}

				if !reconnectAt.IsZero() && !reconnectAt.After(now) {
					reconnectAt = time.Time{}
					// a new connection gets a new session; any answer to a
					// refresh sent on the old one no longer matters
					pending = pendingRefresh{}

					wswg.lock.Lock()
					wswg.refreshAt = time.Time{}
					if err := wswg.reconnect(lifetimeCtx, endpoint); err != nil {
						log.Printf("reconnect failed: %s", err)

						// Failed relays wait for replacement, so the owner
						// must retain their retry until Connect succeeds.
						if resetPending {
							reconnectAt = time.Now().Add(reconnectInterval)
						}
						if wswg.prov != nil {
							wswg.scheduleRefresh(wswg.prov)
						}
					} else {
						resetPending = false
					}
					wswg.lock.Unlock()
				}

			case reply := <-wswg.refreshReplies:
				if pending.conn == nil || reply.conn != pending.conn {
					continue // not the answer we're waiting for
				}

				token := pending.token
				pending = pendingRefresh{}

				if wswg.refreshAnswered(token, reply.res) && reconnectAt.IsZero() {
					reconnectAt = time.Now()
				}

			case <-lifetimeCtx.Done():
				return

			case <-c:
				if reconnectAt.IsZero() {
					reconnectAt = time.Now().Add(reconnectInterval)
				}

			case failed := <-wswg.reset:
				// Requests can arrive after replacement even if the sender
				// checked identity before sending. Only reset their socket.
				wswg.lock.RLock()
				current := wswg.wsConn
				wswg.lock.RUnlock()
				if failed != current {
					continue
				}
				resetPending = true
				if reconnectAt.IsZero() {
					reconnectAt = time.Now().Add(reconnectInterval)
				}
			}
		}
	}()

	go func() {
		go wswg.ws2wg(lifetimeCtx)
		go wswg.wg2ws(lifetimeCtx)

		zeroLenMsg := make([]byte, 4)

		for lifetimeCtx.Err() == nil {
			time.Sleep(1 * time.Second)

			if wswg.lastIo() > (1 * time.Second) {
				wswg.lock.RLock()
				c := wswg.wsConn
				wswg.lock.RUnlock()

				if err := wswg.wsWrite(c, zeroLenMsg); err != nil {
					wswg.resetConn(lifetimeCtx, c, err)
				}
			}
		}
	}()
}

// handshakeError retains only the numeric HTTP result, never response headers or body.
type handshakeError struct {
	cause  error
	status int
}

func (e *handshakeError) Error() string       { return e.cause.Error() }
func (e *handshakeError) Unwrap() error       { return e.cause }
func (e *handshakeError) HTTPStatusCode() int { return e.status }
