package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/env"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/metrics"
	"github.com/superfly/flyctl/internal/metrics/synthetics"
	"github.com/superfly/flyctl/internal/sentry"
	"github.com/superfly/flyctl/internal/wireguard"
	"github.com/superfly/flyctl/wg"
	"golang.org/x/sync/errgroup"
)

type Options struct {
	Socket           string
	Logger           *log.Logger
	Background       bool
	ConfigFile       string
	ConfigWebsockets bool

	// TokenMode makes the agent build tunnels by authenticating to
	// TokenGateway with the session's macaroons instead of registering
	// peers through the API. It's the local config's say: the
	// wireguard-token-mode feature flag, evaluated for the user each time a
	// tunnel is built, can turn token mode on for a user whose local config
	// has it off (see server.tokenModeFor).
	TokenMode    bool
	TokenGateway string
}

func Run(ctx context.Context, opt Options) (err error) {
	var l net.Listener
	if l, err = bind(opt.Socket); err != nil {
		opt.Logger.Print(err)

		return
	}
	// serve will close the listener

	var latestChangeAt time.Time
	if latestChangeAt, err = latestChange(opt.ConfigFile); err != nil {
		_ = l.Close()

		opt.Logger.Print(err)

		return
	}

	toks := config.Tokens(ctx)

	monitorCtx, cancelMonitorCause := context.WithCancelCause(ctx)

	cancelMonitor := func() { cancelMonitorCause(fmt.Errorf("agent token monitoring stopped: %w", context.Canceled)) }
	syncTokens, _ := config.MonitorTokens(monitorCtx, toks, nil)

	synthetics.StartSyntheticsMonitoringAgent(ctx)

	err = (&server{
		Options:               opt,
		listener:              l,
		runCtx:                ctx,
		currentChange:         latestChangeAt,
		tunnels:               make(map[tunnelKey]*wg.Tunnel),
		tokens:                toks,
		syncTokens:            syncTokens,
		cancelTokenMonitoring: cancelMonitor,
		peerValidation:        peerValidationSchedule{jitter: jitterTenPercent},
		validatePeersNow:      make(chan struct{}, 1),
	}).serve(ctx, l)

	return
}

type bindError struct{ error }

func (be bindError) Unwrap() error { return be.error }

func bindUnixSocket(socket string) (net.Listener, error) {
	if len(socket) > agent.MaxUnixSocketPath {
		return nil, flyerr.Expected(fmt.Errorf("socket path %q is %d bytes, over the %d-byte unix socket limit: set %s (or TMPDIR, in isolated mode) to a shorter path", socket, len(socket), agent.MaxUnixSocketPath, agent.SocketPathEnvKey))
	}

	l, err := net.Listen("unix", socket)
	if err != nil {
		return nil, fmt.Errorf("failed binding: %w", err)
	}

	return l, nil
}

func bind(socket string) (l net.Listener, err error) {
	defer func() {
		if err != nil {
			sentry.CaptureException(bindError{err})
		}
	}()

	if err = removeSocket(socket); err != nil {
		err = fmt.Errorf("failed removing existing socket: %w", err)

		return
	}

	return bindSocket(socket)
}

// latestChange returns the config file's modification time, or the zero
// time if it doesn't exist yet: token-mode agents never write one, so a
// fresh machine authenticated only by FLY_API_TOKEN has none.
func latestChange(path string) (at time.Time, err error) {
	info, err := os.Stat(path)
	switch {
	case err == nil:
		return info.ModTime(), nil
	case errors.Is(err, fs.ErrNotExist):
		return time.Time{}, nil
	default:
		return time.Time{}, fmt.Errorf("can't stat config file: %w", err)
	}
}

type tunnelKey struct {
	orgSlug     string
	networkName string
}

func (tk tunnelKey) String() string {
	if tk.networkName == "" {
		return tk.orgSlug
	}

	return tk.orgSlug + "/" + tk.networkName
}

type server struct {
	Options

	listener net.Listener

	runCtx        context.Context
	mu            sync.Mutex
	currentChange time.Time
	tunnels       map[tunnelKey]*wg.Tunnel

	// tokMu guards the three below, separately from mu so that code running
	// under mu (tunnel construction, which presents tokens) can read them.
	tokMu                 sync.RWMutex
	tokens                *tokens.Tokens
	cancelTokenMonitoring func()
	syncTokens            func() error

	// tokenModeFlag evaluates the wireguard-token-mode feature flag for a
	// user; nil selects evaluateTokenModeFlag. Tests inject a stub.
	tokenModeFlag func(ctx context.Context, userID int) (bool, error)
	flagClients   flagClients

	peerValidation   peerValidationSchedule
	validatePeersNow chan struct{}
	// pruneInvalidPeers is a test stub; nil selects wireguard.PruneInvalidPeers.
	pruneInvalidPeers func(ctx context.Context) error

	// lastReconnect is when each tunnel was last reconnected after a failed
	// probe. Guarded by mu.
	lastReconnect map[tunnelKey]time.Time
	// probeLookup, connectTunnel and closeTunnel are test stubs; nil selects
	// the real DNS lookup, connection and close.
	probeLookup   func(ctx context.Context, tunnel *wg.Tunnel) error
	connectTunnel func(ctx context.Context, state *wg.WireGuardState) (*wg.Tunnel, error)
	closeTunnel   func(tunnel *wg.Tunnel) error
}

// tunnelReconnectGap is the least time between two reconnects of one tunnel,
// so a command retried every few seconds doesn't churn it.
const tunnelReconnectGap = 30 * time.Second

// probeTimeout is how long one probe waits for an answer. A variable so
// tests can shorten it.
var probeTimeout = 5 * time.Second

type terminateError struct{ error }

func (te terminateError) Unwrap() error { return te.error }

var errShutdown = errors.New("shutdown")

func (s *server) serve(parent context.Context, l net.Listener) (err error) {
	eg, ctx := errgroup.WithContext(parent)

	eg.Go(func() error {
		<-ctx.Done()

		if err := l.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			s.printf("failed closing listener: %v", err)
		}

		return errShutdown
	})

	eg.Go(func() error {
		s.clean(ctx)

		return nil
	})

	eg.Go(func() (err error) {
		s.printf("OK %d", os.Getpid())
		defer s.print("QUIT")

		var sID uint64

		for {
			var conn net.Conn
			if conn, err = s.listener.Accept(); err == nil {
				eg.Go(func() error {
					runSession(ctx, s, conn, id(atomic.AddUint64(&sID, 1)))

					return nil
				})

				continue
			}

			switch ne, ok := err.(net.Error); {
			case ok && ne.Temporary():
				continue
			case errors.Is(err, net.ErrClosed):
				err = errShutdown

				s.print("shutting down ...")
			default:
				s.printf("encountered terminal error: %v", err)
			}

			return
		}
	})

	switch err = eg.Wait(); {
	default:
		sentry.CaptureException(terminateError{err})
	case errors.Is(err, errShutdown):
		err = nil // we initiated the shutdown
	}

	return
}

func (s *server) shutdown() {
	_ = s.listener.Close()
}

func (s *server) checkForConfigChange() (err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var at time.Time
	if at, err = latestChange(s.ConfigFile); err != nil {
		err = fmt.Errorf("can't stat config file: %w", err)

		return
	}

	if at.After(s.currentChange) {
		s.currentChange = at

		if err = s.validateTunnelsUnlocked(); err != nil {
			err = fmt.Errorf("can't validate peers: %w", err)
		} else {
			s.printf("config change at: %v", s.currentChange)
		}
	}

	return
}

// buildTunnel returns the tunnel for org/network, building it if needed.
// sessionToks are the tokens the client sent, nil if none; see tokensFor.
func (s *server) buildTunnel(ctx context.Context, org *fly.Organization, reestablish bool, network string, client flyutil.Client, sessionToks *tokens.Tokens) (tunnel *wg.Tunnel, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tk := tunnelKey{orgSlug: org.Slug, networkName: network}

	// not checking the region is intentional, it's static during the lifetime of the agent
	if tunnel = s.tunnels[tk]; tunnel != nil && !reestablish {
		// tunnel already exists
		return
	}

	websocketsOnly := s.websocketsOnly()

	var transport string
	if s.tokenModeFor(ctx, client, sessionToks) {
		transport = "token"

		if tunnel, err = s.buildTokenTunnel(ctx, org, network, sessionToks, !websocketsOnly); err != nil {
			s.reportTokenFailure(tk, err, nil)

			return
		}
	} else {
		var state *wg.WireGuardState
		if state, err = wireguard.StateForOrg(ctx, client, org.ID, org.Slug, os.Getenv("FLY_AGENT_WG_REGION"), "", reestablish, network); err != nil {
			return
		}

		transport = "udp"
		if websocketsOnly {
			transport = "websocket"

			if tunnel, err = wg.ConnectWS(ctx, state); err != nil {
				return
			}
		} else {
			if tunnel, err = wg.Connect(ctx, state); err != nil {
				return
			}
		}
	}

	// use the agent's run context: the session context may be gone before the
	// send completes
	metrics.AgentWireGuardTransport(s.runCtx, transport)

	if old := s.tunnels[tk]; old != nil {
		s.printf("replacing tunnel for %s", tk)

		if err := old.Close(); err != nil {
			s.printf("failed closing replaced tunnel: %v", err)
		}
	}

	s.tunnels[tk] = tunnel

	if tunnel.Ephemeral() {
		go s.watchTunnel(tk, tunnel)
	}

	return
}

// buildTokenTunnel connects to the token gateway with a fresh keypair. The
// gateway allocates the peer inline and keeps it only as long as the token
// verifies, so nothing is registered with the API or written to the config
// file. With udp, WireGuard goes to the gateway's direct IP over UDP when it
// has one, rather than over the websocket. Callers must hold s.mu.
func (s *server) buildTokenTunnel(ctx context.Context, org *fly.Organization, network string, sessionToks *tokens.Tokens, udp bool) (*wg.Tunnel, error) {
	if s.tokensFor(sessionToks).MacaroonsOnly().Empty() {
		return nil, errors.New("access token is too old, please reauthenticate")
	}

	// the gateway looks orgs up by their real slug; "personal" is an API alias
	slug := org.RawSlug
	if slug == "" {
		slug = org.Slug
	}

	pubkey, privkey := wireguard.C25519pair()

	state := &wg.WireGuardState{
		Org:          org.Slug,
		Name:         wg.TokenPeerName(pubkey),
		LocalPublic:  pubkey,
		LocalPrivate: privkey,
	}

	s.printf("connecting to token gateway %s for %s (network %q) as %s", s.TokenGateway, slug, network, state.Name)

	tunnel, err := wg.ConnectToken(ctx, state, s.TokenGateway, &wg.TokenAuth{
		// resolved on every (re-)connection, so the tunnel follows the
		// agent's current, monitored tokens even after they're replaced
		Token:       func() string { return s.tokensFor(sessionToks).MacaroonsOnly().FlapsHeader() },
		OrgSlug:     slug,
		NetworkName: network,
	}, udp)
	if err != nil {
		return nil, fmt.Errorf("token-mode WireGuard via %s: %w", s.TokenGateway, err)
	}

	if prov := tunnel.Provision(); prov != nil {
		s.printf("token gateway provisioned %s: peer %s, dns %s, expires %s", state.Name, prov.PeerIP, prov.DNS, prov.ExpiresAt.Format(time.RFC3339))
	}

	return tunnel, nil
}

// reportTokenFailure records a token-mode establish failure or tunnel death
// in metrics, and in Sentry when it's not an expected outcome.
func (s *server) reportTokenFailure(tk tunnelKey, err error, prov *wg.TokenProvision) {
	reason := failureReason(err)

	// the agent's run context: the session's may be gone already
	metrics.AgentWireGuardTransportFailure(s.runCtx, "token", reason)

	if !unexpectedTokenFailure(reason, prov, time.Now()) {
		return
	}

	opts := []sentry.CaptureOption{
		sentry.WithTag("feature", "agent-wireguard-token"),
		sentry.WithTag("gateway", s.TokenGateway),
		sentry.WithTag("reason", reason),
		sentry.WithContexts(map[string]sentry.Context{
			"organization": map[string]any{
				"slug":    tk.orgSlug,
				"network": tk.networkName,
			},
		}),
	}
	if prov != nil {
		opts = append(opts, sentry.WithContext("provision", map[string]any{
			"peer_ip":    prov.PeerIP,
			"expires_at": prov.ExpiresAt.Format(time.RFC3339),
		}))
	}

	sentry.CaptureException(err, opts...)
}

// watchTunnel forgets a token-mode tunnel once the gateway has rejected it
// for good (token expired or revoked), so the next establish builds a fresh
// one instead of clients hanging on a dead tunnel.
func (s *server) watchTunnel(tk tunnelKey, tunnel *wg.Tunnel) {
	<-tunnel.Done()

	err := tunnel.Err()
	if err == nil {
		return // closed by us
	}

	s.printf("tunnel for %s died: %v", tk, err)
	s.reportTokenFailure(tk, err, tunnel.Provision())

	s.mu.Lock()
	if s.tunnels[tk] == tunnel {
		delete(s.tunnels, tk)
	}
	s.mu.Unlock()

	if err := tunnel.Close(); err != nil {
		s.printf("failed closing dead tunnel: %v", err)
	}
}

func (s *server) fetchInstances(ctx context.Context, tunnel *wg.Tunnel, app string) (*agent.Instances, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, 30*time.Second, fmt.Errorf("fetching agent instances: %w", context.DeadlineExceeded))
	defer cancel()

	regionsv, err := tunnel.LookupTXT(ctx, fmt.Sprintf("regions.%s.internal", app))
	if err != nil {
		return nil, fmt.Errorf("look up regions for %s: %w", app, err)
	}

	var regions string

	if len(regionsv) > 0 {
		regions = strings.Trim(regionsv[0], " \t")
	}

	if regions == "" {
		return nil, fmt.Errorf("can't find deployed regions for %s", app)
	}

	ret := &agent.Instances{}

	for region := range strings.SplitSeq(regions, ",") {
		name := fmt.Sprintf("%s.%s.internal", region, app)
		addrs, err := tunnel.LookupAAAA(ctx, name)
		if err != nil {
			s.printf("can't lookup records for %s: %s", name, err)

			continue
		}

		if len(addrs) == 1 {
			ret.Labels = append(ret.Labels, name)
			ret.Addresses = append(ret.Addresses, addrs[0].String())

			continue
		}

		for _, addr := range addrs {
			ret.Labels = append(ret.Labels, fmt.Sprintf("%s (%s)", region, addr))
			ret.Addresses = append(ret.Addresses, addr.String())
		}
	}

	return ret, nil
}

func (s *server) tunnelFor(slug, network string) *wg.Tunnel {
	s.mu.Lock()
	defer s.mu.Unlock()

	tk := tunnelKey{orgSlug: slug, networkName: network}

	return s.tunnels[tk]
}

// tunnelStatuses describes every tunnel the agent holds for the org with
// the real slug (never "personal"; see fetchOrg), ordered by network.
func (s *server) tunnelStatuses(slug string) []wg.TunnelStatus {
	type held struct {
		key    tunnelKey
		tunnel *wg.Tunnel
	}

	s.mu.Lock()

	var tunnels []held
	for tk, tunnel := range s.tunnels {
		if tk.orgSlug == slug {
			tunnels = append(tunnels, held{tk, tunnel})
		}
	}
	s.mu.Unlock()

	// outside s.mu: a tunnel's status waits on its own lock, which a
	// rebuild holds
	statuses := make([]wg.TunnelStatus, 0, len(tunnels))
	for _, h := range tunnels {
		st := h.tunnel.Status()
		st.Org = h.key.orgSlug
		st.Network = h.key.networkName

		statuses = append(statuses, st)
	}

	slices.SortFunc(statuses, func(a, b wg.TunnelStatus) int {
		return strings.Compare(a.Network, b.Network)
	})

	return statuses
}

func (s *server) probeTunnel(ctx context.Context, slug, network string) (err error) {
	tunnel := s.tunnelFor(slug, network)
	if tunnel == nil {
		err = agent.ErrTunnelUnavailable

		return
	}

	s.printf("probing %q ...", slug)

	err = s.probeOnce(ctx, tunnel)
	if err != nil && !tunnel.Ephemeral() && ctx.Err() == nil {
		// the peer may have been removed on web
		s.requestPeerValidation()

		// A tunnel can also stop answering while its peer is still valid.
		// This agent outlives the commands that use it, so the dead tunnel
		// would fail every one of them until the agent restarts. Reconnect
		// with the same peer, which needs nothing from the API, and probe
		// once more.
		if fresh := s.reconnectTunnel(ctx, slug, network, tunnel); fresh != nil {
			s.printf("reconnected the tunnel for %q, probing again ...", slug)
			err = s.probeOnce(ctx, fresh)
		}
	}

	if err != nil {
		// anytime you change the error message here, you need to update https://github.com/superfly/flyctl/blob/df7529f6da985a662853ffc7003f57ee3c9d8e42/internal/build/imgsrc/docker.go#L370
		if errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("timed out (%w)", err)
		}
		err = fmt.Errorf("Error contacting Fly.io API when probing %q: %w", slug, err)

		return
	}

	s.printf("%q probed.", slug)

	return
}

// probeOnce looks up _api.internal through tunnel, giving up after
// probeTimeout.
func (s *server) probeOnce(ctx context.Context, tunnel *wg.Tunnel) error {
	ctx, cancel := context.WithTimeoutCause(ctx, probeTimeout, fmt.Errorf("probing WireGuard tunnel: %w", context.DeadlineExceeded))
	defer cancel()

	if s.probeLookup != nil {
		return s.probeLookup(ctx, tunnel)
	}

	_, err := tunnel.LookupAAAA(ctx, "_api.internal")

	return err
}

// reconnectTunnel replaces stale, a tunnel that stopped answering, with a new
// connection made from the same WireGuard state, and returns it. It returns
// nil when it did not reconnect: the tunnel was already replaced or removed,
// it was reconnected less than tunnelReconnectGap ago, or connecting failed.
func (s *server) reconnectTunnel(ctx context.Context, slug, network string, stale *wg.Tunnel) *wg.Tunnel {
	s.mu.Lock()
	defer s.mu.Unlock()

	tk := tunnelKey{orgSlug: slug, networkName: network}
	if s.tunnels[tk] != stale || stale.State == nil {
		return nil
	}

	now := time.Now()
	if last, ok := s.lastReconnect[tk]; ok && now.Sub(last) < tunnelReconnectGap {
		return nil
	}
	if s.lastReconnect == nil {
		s.lastReconnect = make(map[tunnelKey]time.Time)
	}
	s.lastReconnect[tk] = now

	connect := s.connectTunnel
	if connect == nil {
		connect = wg.Connect
		if s.websocketsOnly() {
			connect = wg.ConnectWS
		}
	}

	fresh, err := connect(ctx, stale.State)
	if err != nil {
		s.printf("failed reconnecting the tunnel for %s: %v", tk, err)

		return nil
	}

	s.tunnels[tk] = fresh

	closeTunnel := s.closeTunnel
	if closeTunnel == nil {
		closeTunnel = (*wg.Tunnel).Close
	}
	if err := closeTunnel(stale); err != nil {
		s.printf("failed closing replaced tunnel: %v", err)
	}

	return fresh
}

// websocketsOnly reports whether tunnels carry WireGuard over websockets
// rather than UDP.
func (s *server) websocketsOnly() bool {
	return env.IsCI() || os.Getenv("WSWG") != "" || s.ConfigWebsockets
}

func (s *server) validateTunnels() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.validateTunnelsUnlocked()
}

func (s *server) validateTunnelsUnlocked() error {
	peers, err := wireguard.GetWireGuardState()
	if err != nil {
		return err
	}

	for slug, tunnel := range s.tunnels {
		if tunnel.Ephemeral() {
			// provisioned inline by the token gateway; not in the config file
			continue
		}

		sk := slug.orgSlug
		if slug.networkName != "" {
			sk = fmt.Sprintf("%s-%s", sk, slug.networkName)
		}

		s.printf("%s, %+v", sk, peers)

		if peers[sk] == nil {
			delete(s.tunnels, slug)

			s.printf("no peer for '%s' in config - closing tunnel ...", slug)

			if err := tunnel.Close(); err != nil {
				s.printf("failed closing tunnel: %v", err)
			}

		}
	}

	return nil
}

func (s *server) clean(ctx context.Context) {
	ticker := time.NewTicker(tunnelCheckInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.validatePeersNow:
		}

		// token-mode peers aren't registered with the API; nothing to prune
		if now := time.Now(); !s.TokenMode && s.peerValidation.due(now) {
			err := s.validatePeers(ctx)
			s.peerValidation.done(now, err)
			if err != nil {
				s.printf("failed pruning invalid peers: %v", err)
			} else {
				s.print("validated wireguard peers")
			}
		}

		if err := s.validateTunnels(); err != nil {
			s.printf("failed validating tunnels: %v", err)
		}
	}
}

// GetClient returns an API client that uses the server's tokens. Sessions may
// have their own tokens, so should use session.getClient instead.
func (s *server) GetClient(ctx context.Context) flyutil.Client {
	return flyutil.NewClientFromOptions(ctx, fly.ClientOptions{Tokens: s.GetTokens()})
}

// GetTokens returns the server's tokens. Sessions may have their own, so
// should use session.getTokens instead.
func (s *server) GetTokens() *tokens.Tokens {
	s.tokMu.RLock()
	defer s.tokMu.RUnlock()

	return s.tokens
}

// tokensFromFile synchronizes the shared monitored tokens before a session
// uses them. Other config files remain independent of the server's tokens.
func (s *server) tokensFromFile(file string) (*tokens.Tokens, error) {
	s.tokMu.RLock()
	current, syncTokens := s.tokens, s.syncTokens
	s.tokMu.RUnlock()
	// A file-backed token source is never replaced by client promotion.
	if file != "" && file == current.FromFile() {
		if err := syncTokens(); err != nil {
			return nil, err
		}
		return current, nil
	}
	token, err := config.ReadAccessToken(file)
	if err != nil {
		return nil, err
	}

	return tokens.ParseFromFile(token, file), nil
}

// tokensFor returns the tokens to act with on behalf of a client that sent
// sessionToks (nil if it sent none): the client's, except that a client
// reading the same config file the server monitors gets the server's
// current copy. The client's is a one-shot snapshot, while the server's is
// kept fresh (refreshed discharges, new org tokens, replacement via
// UpdateTokensFromClient) for as long as a tunnel built from it lives.
// set-token synchronizes same-file credentials before this selection.
func (s *server) tokensFor(sessionToks *tokens.Tokens) *tokens.Tokens {
	cur := s.GetTokens()

	if sessionToks == nil {
		return cur
	}

	if file := sessionToks.FromFile(); file != "" && file == cur.FromFile() {
		return cur
	}

	return sessionToks
}

// UpdateTokensFromClient replaces the server's tokens with those from the
// client if the new ones seem better. Specifically, if the agent was started
// with `FLY_API_TOKEN`, but a later client is using tokens form a config file.
func (s *server) UpdateTokensFromClient(t *tokens.Tokens) {
	s.tokMu.Lock()
	defer s.tokMu.Unlock()

	if s.tokens.FromFile() != "" || t.FromFile() == "" {
		return
	}

	s.print("received new tokens from client")

	s.cancelTokenMonitoring()

	monitorCtx, cancelMonitorCause := context.WithCancelCause(s.runCtx)

	cancelMonitor := func() { cancelMonitorCause(fmt.Errorf("agent token monitoring replaced: %w", context.Canceled)) }
	syncTokens, _ := config.MonitorTokens(monitorCtx, t, nil)

	s.tokens = t
	s.syncTokens = syncTokens
	s.cancelTokenMonitoring = cancelMonitor
}

func (s *server) print(v ...any) {
	s.Logger.Print(v...)
}

func (s *server) printf(format string, v ...any) {
	s.Logger.Printf(format, v...)
}
