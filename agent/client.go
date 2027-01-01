package agent

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/azazeal/pause"
	"github.com/fsnotify/fsnotify"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"

	"github.com/superfly/flyctl/agent/internal/proto"
	"github.com/superfly/flyctl/gql"
	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/sentry"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/version"
	"github.com/superfly/flyctl/internal/wireguard"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/terminal"
	"github.com/superfly/flyctl/wg"
)

// Establish starts the daemon, if necessary, and returns a client to it.
func Establish(ctx context.Context, apiClient wireguard.WebClient) (*Client, error) {
	c := newClient("unix", PathToSocket())

	// Token-mode peers live at the gateway, not in the config file or the
	// API: nothing to prune, no round-trip. A running agent's mode was fixed
	// when it started, so ask it; one we're about to start gets ours.
	prune := func() error {
		return wireguard.PruneInvalidPeers(ctx, apiClient)
	}

	res, err := c.Ping(ctx)
	if err != nil {
		if !TokenModeEnabled() {
			if err := prune(); err != nil {
				return nil, tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorWireGuardPeerValidation)
			}
		}

		if Isolated() {
			return StartDaemon(ctx)
		}
		started, startErr := startDaemon(ctx)
		if _, busy := startErr.(alreadyStartingError); !busy {
			return started, startErr
		}

		// If the other agent is ready, use the usual peer and version checks below.
		if res, err = c.pingStarted(ctx, startErr); err != nil {
			return nil, err
		}
	}

	// A running agent keeps its own copy of the saved peers, so pruning the
	// config file wouldn't reach it. Remember what web rejected instead.
	if !res.TokenMode {
		if c.rejectedPeerIPs, err = wireguard.InvalidPeers(ctx, apiClient); err != nil {
			return nil, tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorWireGuardPeerValidation)
		}
	}

	resVer, err := version.Parse(res.Version)
	if err != nil {
		return nil, err
	}

	// Seems like the flyctl agent version is set when the agent is started,
	// so, in development, it can't ever be equal to the flyctl version,
	// which seems to be set at build time.
	if buildinfo.Version().Equal(resVer) || (buildinfo.Version().Channel == "dev" && buildinfo.Version().Newer(resVer)) {
		return c, nil
	}

	// TODO: log this instead
	msg := fmt.Sprintf("The running flyctl agent (v%s) is older than the current flyctl (v%s).", res.Version, buildinfo.Version())

	logger := logger.MaybeFromContext(ctx)
	if logger != nil {
		logger.Warn(msg)
	} else {
		fmt.Fprintln(os.Stderr, msg)
	}

	if !res.Background {
		return c, nil
	}

	const stopMessage = "The out-of-date agent will be shut down along with existing wireguard connections. The new agent will start automatically as needed."
	if logger != nil {
		logger.Warn(stopMessage)
	} else {
		fmt.Fprintln(os.Stderr, stopMessage)
	}

	if err := c.Kill(ctx); err != nil && !agentGone(err) {
		err = fmt.Errorf("failed stopping agent: %w", err)

		if logger != nil {
			logger.Error(err)
		} else {
			fmt.Fprintln(os.Stderr, err)
		}

		return nil, err
	}

	// wait for the agent to exit
	waitUntilDeleted(ctx, PathToSocket(), time.Second)

	// Another command may already have replaced the old agent and released
	// the start lock. Check before starting another process, without killing
	// an incompatible replacement.
	started := newClient("unix", PathToSocket())
	_, err = started.pingCurrent(ctx)
	if err != nil && !errors.Is(err, errAgentVersionMismatch) && ctx.Err() == nil {
		started, err = startDaemon(ctx)
		if _, busy := err.(alreadyStartingError); busy {
			started = newClient("unix", PathToSocket())
			_, err = started.pingStarted(ctx, err)
		} else if err == nil {
			// Startup can also find a replacement that arrived after our
			// check. A successful dial alone doesn't verify its version.
			_, err = started.pingCurrent(ctx)
		}
	}
	if err != nil {
		return nil, err
	}
	started.rejectedPeerIPs = c.rejectedPeerIPs

	return started, nil
}

// pingStarted pings an agent that another command is starting, after startErr
// said that command holds the start lock. It can still hold the lock once its
// agent is ready, so check once. If there is no agent of this version to use,
// startErr is reported and returned.
func (c *Client) pingStarted(ctx context.Context, startErr error) (PingResponse, error) {
	res, err := c.pingCurrent(ctx)
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	if err != nil {
		sentry.CaptureException(startErr, sentry.WithTraceID(ctx))

		return res, startErr
	}

	return res, nil
}

var errAgentVersionMismatch = errors.New("running agent version does not match current flyctl")

func (c *Client) pingCurrent(ctx context.Context) (PingResponse, error) {
	probe, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()

	res, err := c.Ping(probe)
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	if err != nil && probe.Err() != nil {
		return res, probe.Err()
	}
	if err == nil && res.Version != buildinfo.Version().String() {
		err = fmt.Errorf("%w: got %q, want %q", errAgentVersionMismatch, res.Version, buildinfo.Version())
	}

	return res, err
}

// agentGone reports whether a request failed in a way that means its agent has
// most likely exited or is exiting. Commands run side by side after an upgrade
// all find the same old agent, and only one of them gets to stop it.
func agentGone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || // its socket is removed
		errors.Is(err, syscall.ECONNREFUSED) || // nothing listens on its socket
		errors.Is(err, io.EOF) || // it hung up before replying
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET)
}

// Use fsnotify to wait until a file is deleted, fallback to a timeout on any error.
func waitUntilDeleted(ctx context.Context, path string, timeout time.Duration) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		time.Sleep(timeout)

		return
	}
	defer watcher.Close()

	if err = watcher.Add(path); err != nil {
		return
	}
	t := time.NewTimer(timeout)
	defer t.Stop()

	for {
		select {
		case <-t.C:
			return
		case <-ctx.Done():
			return
		case event := <-watcher.Events:
			if event.Has(fsnotify.Remove) {
				return
			}
		}
	}
}

func newClient(network, addr string) *Client {
	return &Client{
		network: network,
		address: addr,
	}
}

var ErrAgentNotRunning = errors.New("agent not running")

func Dial(ctx context.Context, network, addr string) (*Client, error) {
	client := newClient(network, addr)

	if _, err := client.Ping(ctx); err != nil {
		// if the agen't isn't running the error will be "connect: file or directory not found"
		// catch it and return a sentinel error
		var syscallErr *os.SyscallError
		if errors.As(err, &syscallErr) && syscallErr.Err == syscall.ENOENT {
			return nil, ErrAgentNotRunning
		}

		return nil, err
	}

	return client, nil
}

func DefaultClient(ctx context.Context) (*Client, error) {
	return Dial(ctx, "unix", PathToSocket())
}

const (
	cycle        = time.Second / 20
	dnsPollCycle = time.Second
	dnsWait      = 4 * time.Minute
)

type Client struct {
	network            string
	address            string
	dialer             net.Dialer
	agentRefusedTokens bool
	errorDiagnostics   atomic.Bool
	tunnelTracing      atomic.Bool
	// rejectedPeerIPs are the saved peers web no longer knows.
	rejectedPeerIPs []string
}

var errDone = errors.New("done")

func (c *Client) do(ctx context.Context, fn func(net.Conn) error) (err error) {
	if c.agentRefusedTokens {
		return c.doNoTokens(ctx, fn)
	}

	toks := config.Tokens(ctx)
	if toks.Empty() {
		return c.doNoTokens(ctx, fn)
	}

	var tokArgs []string
	if file := toks.FromFile(); file != "" {
		tokArgs = append(tokArgs, "cfg", file)
	} else {
		tokArgs = append(tokArgs, "str", toks.All())
	}

	return c.doNoTokens(ctx, func(conn net.Conn) error {
		if err := proto.Write(conn, "set-token", tokArgs...); err != nil {
			return err
		}

		data, err := proto.Read(conn)

		switch {
		case err == nil && string(data) == "ok":
			return fn(conn)
		case err != nil:
			return err
		case isError(data):
			c.agentRefusedTokens = true

			return c.do(ctx, fn)
		default:
			return err
		}
	})
}

func (c *Client) doNoTokens(parent context.Context, fn func(net.Conn) error) (err error) {
	var conn net.Conn
	if conn, err = c.dialContext(parent); err != nil {
		return err
	}

	eg, ctx := errgroup.WithContext(parent)

	eg.Go(func() (err error) {
		<-ctx.Done()

		if err = conn.Close(); err == nil {
			err = net.ErrClosed
		}

		return
	})

	eg.Go(func() (err error) {
		if err = fn(conn); err == nil {
			err = errDone
		}

		return
	})

	if err = eg.Wait(); errors.Is(err, errDone) {
		err = nil
	}

	return
}

func (c *Client) Kill(ctx context.Context) error {
	return c.do(ctx, func(conn net.Conn) error {
		return proto.Write(conn, "kill")
	})
}

type PingResponse struct {
	PID        int
	Version    string
	Background bool
	// TokenMode reports whether the agent provisions peers at the token
	// gateway; absent (false) from agents predating it.
	TokenMode bool
	// ErrorDiagnostics advertises opt-in structured tunnel errors.
	ErrorDiagnostics bool
	// TunnelTracing advertises traceparent propagation and timed replies.
	TunnelTracing bool
}

type errInvalidResponse []byte

func (err errInvalidResponse) Error() string {
	return fmt.Sprintf("invalid server response: %q", string(err))
}

func (c *Client) Ping(ctx context.Context) (res PingResponse, err error) {
	err = c.do(ctx, func(conn net.Conn) (err error) {
		if err = proto.Write(conn, "ping"); err != nil {
			return
		}

		var data []byte
		if data, err = proto.Read(conn); err != nil {
			return
		}

		if isOK(data) {
			err = unmarshal(&res, data)
		} else {
			err = errInvalidResponse(data)
		}

		return
	})

	if err == nil {
		c.errorDiagnostics.Store(res.ErrorDiagnostics)
		c.tunnelTracing.Store(res.TunnelTracing)
	}

	return
}

const okPrefix = "ok "

func isOK(data []byte) bool {
	return isPrefixedWith(data, okPrefix)
}

func extractOK(data []byte) []byte {
	return data[len(okPrefix):]
}

const errorPrefix = "err "

func isError(data []byte) bool {
	return isPrefixedWith(data, errorPrefix)
}

func extractError(data []byte) error {
	msg := data[len(errorPrefix):]

	return errors.New(string(msg))
}

func isPrefixedWith(data []byte, prefix string) bool {
	return strings.HasPrefix(string(data), prefix)
}

type EstablishResponse struct {
	WireGuardState *wg.WireGuardState
	TunnelConfig   *wg.Config
}

// tunnelOrg uses the established identity when available, retaining the
// requested slug for older agents that omit it.
func tunnelOrg(state *wg.WireGuardState, fallback string) string {
	if state != nil && state.Org != "" {
		return state.Org
	}
	return fallback
}

// doNoTokens closes the socket to interrupt an exchange. Either the closing
// goroutine or the interrupted read/write can finish first.
func tunnelCommandError(ctx context.Context, err error) error {
	if op, ok := err.(*net.OpError); ok && (op.Op == "read" || op.Op == "write") {
		if op.Err != net.ErrClosed {
			return err
		}
	} else if err != net.ErrClosed {
		return err
	}

	switch ctx.Err() {
	case context.DeadlineExceeded:
		return context.DeadlineExceeded
	case context.Canceled:
		cause := context.Cause(ctx)
		if cause == context.Canceled {
			return flyerr.Expected(err)
		}
		// main uses signal.NotifyContext. Other causes can include both
		// cancellation and a real failure, so keep the socket error for those.
		if errors.Is(cause, context.Canceled) &&
			(cause.Error() == os.Interrupt.String()+" signal received" || cause.Error() == syscall.SIGTERM.String()+" signal received") {
			return cause
		}
	}

	return err
}

// Traced commands extend the diagnostic protocol. Retry an older verb only
// on a bare unsupported-command reply, never an actual operation failure.
func (c *Client) tunnelCommand(ctx context.Context, verb, slug, network string) (res *EstablishResponse, err error) {
	diagnostic := c.errorDiagnostics.Load()
	var parent string
	var tr *wg.TunnelTrace
	if diagnostic && c.tunnelTracing.Load() && trace.SpanFromContext(ctx).IsRecording() {
		ctx, parent = startTunnelSpan(ctx, verb)
		defer func() { finishTunnelSpan(ctx, verb, tr, err) }()
	}

	for {
		command := verb
		args := []string{slug, network}
		if parent != "" {
			command += "-trace"
			args = append(args, parent)
		} else if diagnostic {
			command += "-diagnostics"
		}

		var data []byte
		err = c.do(ctx, func(conn net.Conn) error {
			if err := proto.Write(conn, command, args...); err != nil {
				return err
			}
			var readErr error
			data, readErr = proto.Read(conn)

			return readErr
		})
		if err != nil {
			return nil, tunnelCommandError(ctx, err)
		}

		switch {
		case diagnostic && string(data) == errorPrefix+ErrUnsupportedCommand.Error():
			// The daemon may have been replaced since Ping.
			if parent != "" {
				parent = ""
				c.tunnelTracing.Store(false)
			} else {
				diagnostic = false
				c.errorDiagnostics.Store(false)
			}
		case isError(data):
			if !diagnostic {
				return nil, extractError(data)
			}
			err = extractDiagnosticError(data)
			if detail, ok := err.(*diagnosticError); ok {
				tr = detail.detail.Trace
			}

			return nil, err
		case verb == "probe" && string(data) == "ok":
			return nil, nil
		case verb == "probe" && parent != "" && isOK(data):
			// A telemetry decoding error must not fail a successful probe.
			_ = unmarshal(&tr, data)
			return nil, nil
		case verb != "probe" && isOK(data):
			var reply struct {
				EstablishResponse
				Trace *wg.TunnelTrace
			}
			if err = unmarshal(&reply, data); err != nil {
				return nil, err
			}
			tr = reply.Trace

			return &reply.EstablishResponse, nil
		default:
			return nil, errInvalidResponse(data)
		}
	}
}

func (c *Client) Establish(ctx context.Context, slug, network string) (res *EstablishResponse, err error) {
	res, err = c.tunnelCommand(ctx, "establish", slug, network)
	// the agent still holds a peer web removed: have it build a new one
	if err == nil && res != nil && res.WireGuardState != nil && slices.Contains(c.rejectedPeerIPs, res.WireGuardState.Peer.Peerip) {
		return c.tunnelCommand(ctx, "reestablish", slug, network)
	}

	return
}

func (c *Client) Reestablish(ctx context.Context, slug, network string) (res *EstablishResponse, err error) {
	return c.tunnelCommand(ctx, "reestablish", slug, network)
}

func (c *Client) Probe(ctx context.Context, slug, network string) error {
	_, err := c.tunnelCommand(ctx, "probe", slug, network)
	return err
}

// ErrUnsupportedCommand is what an agent replies to a command it predates.
var ErrUnsupportedCommand = errors.New("unsupported command")

// Tunnels describes the tunnels the agent holds for the org. It doesn't
// build any.
func (c *Client) Tunnels(ctx context.Context, slug string) (tunnels []wg.TunnelStatus, err error) {
	err = c.do(ctx, func(conn net.Conn) (err error) {
		if err = proto.Write(conn, "tunnels", slug); err != nil {
			return
		}

		var data []byte
		if data, err = proto.Read(conn); err != nil {
			return
		}

		switch {
		default:
			err = errInvalidResponse(data)
		case isOK(data):
			err = unmarshal(&tunnels, data)
		case isError(data):
			if err = extractError(data); err.Error() == ErrUnsupportedCommand.Error() {
				err = ErrUnsupportedCommand
			}
		}

		return
	})

	return
}

func (c *Client) Resolve(ctx context.Context, slug, host, network string) (addr string, err error) {
	err = c.do(ctx, func(conn net.Conn) (err error) {
		if err = proto.Write(conn, "resolve", slug, host, network); err != nil {
			return
		}

		var data []byte
		if data, err = proto.Read(conn); err != nil {
			return
		}

		switch {
		default:
			err = errInvalidResponse(data)
		case string(data) == "ok":
			err = ErrNoSuchHost
		case isOK(data):
			addr = string(extractOK(data))
		case isError(data):
			err = extractError(data)
			if err.Error() == ErrNoSuchHost.Error() {
				err = ErrNoSuchHost
			}
		}

		return
	})

	return
}

func (c *Client) LookupTxt(ctx context.Context, slug, host string) (records []string, err error) {
	err = c.do(ctx, func(conn net.Conn) (err error) {
		if err = proto.Write(conn, "lookupTxt", slug, host); err != nil {
			return
		}

		var data []byte
		if data, err = proto.Read(conn); err != nil {
			return
		}

		switch {
		default:
			err = errInvalidResponse(data)
		case isOK(data):
			err = unmarshal(&records, data)
		case isError(data):
			err = extractError(data)
		}

		return
	})

	return
}

// WaitForTunnel waits for a tunnel to the given org slug to become available
// in the next four minutes.
func (c *Client) WaitForTunnel(parent context.Context, slug, network string) (err error) {
	ctx, cancel := context.WithTimeoutCause(parent, 4*time.Minute, fmt.Errorf("waiting for WireGuard tunnel: %w", context.DeadlineExceeded))
	defer cancel()

	attempts := 0
	var lastProbe error
	retriedTimeout := false
	retryTimedOutProbe := true
	for {
		// A cancellation during backoff can leave one call with a dead context.
		// Preserve the last attempt that actually started with a live budget.
		live := ctx.Err() == nil
		err = c.Probe(ctx, slug, network)
		if live {
			attempts++
			lastProbe = err
			retriedTimeout = !retryTimedOutProbe
		}
		if isTimedOutTunnelProbe(err) && retryTimedOutProbe {
			retryTimedOutProbe = false
		} else if !errors.Is(err, ErrTunnelUnavailable) {
			break
		}

		pause.For(ctx, cycle)
	}

	// Capture the last probe before converting an expired wait to ErrTunnelUnavailable.
	if err != nil {
		trace.SpanFromContext(parent).SetAttributes(
			attribute.Int("wireguard.probe.attempts", attempts),
			attribute.Bool("wireguard.probe.retried_timeout", retriedTimeout),
			attribute.String("wireguard.probe.result", tunnelProbeResult(lastProbe)),
			attribute.String("wireguard.probe.wait_context", tunnelWaitContext(parent, ctx)),
		)
	}
	if parent.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		err = ErrTunnelUnavailable
	}

	return
}

func tunnelProbeResult(err error) string {
	switch {
	case err == nil:
		return "not_attempted"
	case isTimedOutTunnelProbe(err):
		if strings.HasSuffix(err.Error(), ":53: i/o timeout") {
			return "dns_read_timeout"
		}
		return "probe_timeout"
		// Older agent protocol replies carry only the sentinel text.
	case errors.Is(err, ErrTunnelUnavailable), err.Error() == ErrTunnelUnavailable.Error():
		return "tunnel_unavailable"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "other"
	}
}

func tunnelWaitContext(parent, wait context.Context) string {
	switch parent.Err() {
	case context.Canceled:
		return "caller_canceled"
	case context.DeadlineExceeded:
		return "caller_deadline"
	}
	if wait.Err() == context.DeadlineExceeded {
		return "wait_deadline"
	}

	return "active"
}

func isTimedOutTunnelProbe(err error) bool {
	if err == nil {
		return false
	}

	const prefix = `Error contacting Fly.io API when probing "`
	msg, ok := strings.CutPrefix(err.Error(), prefix)
	if !ok {
		return false
	}

	_, detail, ok := strings.Cut(msg, `": `)
	if !ok {
		return false
	}

	return detail == "timed out (context deadline exceeded)" || detail == "dial: i/o timeout" ||
		(strings.HasPrefix(detail, "read tcp ") && strings.HasSuffix(detail, ":53: i/o timeout"))
}

// WaitForDNS waits for a Fly host internal DNS entry to register
func (c *Client) WaitForDNS(parent context.Context, dialer Dialer, slug, host, network string) (err error) {
	return c.waitForDNS(parent, dialer, slug, host, network, dnsWait, dnsPollCycle)
}

func (c *Client) waitForDNS(parent context.Context, dialer Dialer, slug, host, network string, timeout, pollInterval time.Duration) (err error) {
	// Poll the established account, without resolving "personal" each time.
	slug = tunnelOrg(dialer.State(), slug)
	io := iostreams.FromContext(parent)

	if !flag.GetBool(parent, "quiet") {
		io.StartProgressIndicatorMsg(fmt.Sprintf("Waiting for host %s", host))
		defer io.StopProgressIndicator()
	}
	ctx, cancel := context.WithTimeoutCause(parent, timeout, fmt.Errorf("waiting for agent DNS: %w", context.DeadlineExceeded))
	defer cancel()

	for {
		if _, err = c.Resolve(ctx, slug, host, network); err == nil {
			return nil
		}
		if parent.Err() != nil {
			return parent.Err()
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if !errors.Is(err, ErrNoSuchHost) {
			return err
		}
		pause.For(ctx, pollInterval)
		if ctx.Err() != nil {
			if parent.Err() != nil {
				return parent.Err()
			}
			return ErrNoSuchHost
		}
	}
}

func (c *Client) Instances(ctx context.Context, org, app string) (Instances, error) {
	agentChan := make(chan error)
	gqlChan := make(chan instancesResult)
	var agentInstances Instances
	go func() {
		agentChan <- c.do(ctx, func(conn net.Conn) (err error) {
			if err = proto.Write(conn, "instances", org, app); err != nil {
				return
			}

			// this goes out to the network; don't time it out aggressively
			var data []byte
			if data, err = proto.Read(conn); err != nil {
				return
			}

			switch {
			default:
				err = errInvalidResponse(data)
			case isOK(data):
				err = unmarshal(&agentInstances, data)
			case isError(data):
				err = extractError(data)
			}

			return
		})
	}()
	go func() {
		gqlChan <- gqlGetInstances(ctx, org, app)
	}()
	r, err := compareAndChooseResults(ctx, <-gqlChan, &agentInstances, <-agentChan, org, app)
	if err != nil {
		return Instances{}, err
	}

	return *r, nil
}

type instancesResult struct {
	Instances *Instances
	Err       error
}

func compareAndChooseResults(ctx context.Context, gqlResult instancesResult, agentResult *Instances, agentErr error, orgSlug, appName string) (*Instances, error) {
	terminal.Debugf("gqlErr: %v agentErr: %v\n", gqlResult.Err, agentErr)
	if gqlResult.Err != nil && agentErr != nil {
		captureError(ctx, fmt.Errorf("two errors looking up: %s %s: gqlErr: %v agentErr: %v", orgSlug, appName, gqlResult.Err.Error(), agentErr), "agentclient-instances", orgSlug, appName)

		return nil, gqlResult.Err
	} else if gqlResult.Err != nil {
		captureError(ctx, fmt.Errorf("gql error looking up: %s %s: %v", orgSlug, appName, gqlResult.Err), "agentclient-instances", orgSlug, appName)

		return agentResult, nil
	} else if agentErr != nil {
		captureError(ctx, fmt.Errorf("dns error looking up: %s %s: %v", orgSlug, appName, agentErr), "agentclient-instances", orgSlug, appName)

		return gqlResult.Instances, nil
	} else if !arrayEqual(gqlResult.Instances.Addresses, agentResult.Addresses) {
		return gqlResult.Instances, nil
	} else {
		return gqlResult.Instances, nil
	}
}

func captureError(ctx context.Context, err error, feature, orgSlug, appName string) {
	if errors.Is(err, context.Canceled) {
		return
	}
	terminal.Debugf("error: %v\n", err)
	// A caller with a fallback marks its own time limit as expected. Failures
	// the agent reports are plain text, so they never match DeadlineExceeded.
	if errors.Is(err, context.DeadlineExceeded) && flyerr.IsExpected(context.Cause(ctx)) {
		return
	}
	sentry.CaptureException(err,
		sentry.WithTraceID(ctx),
		sentry.WithTag("feature", feature),
		sentry.WithContexts(map[string]sentry.Context{
			"app": map[string]any{
				"name": appName,
			},
			"organization": map[string]any{
				"name": orgSlug,
			},
		}),
	)
}

func arrayEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i, v := range a {
		if v != b[i] {
			return false
		}
	}

	return true
}

func gqlGetInstances(ctx context.Context, orgSlug, appName string) instancesResult {
	gqlClient := flyutil.ClientFromContext(ctx).GenqClient()
	_ = `# @genqlient
	query AgentGetInstances($appName: String!) {
		app(name: $appName) {
			organization {
				slug
			}
			id
			name
			allocations(showCompleted: false) {
				id
				region
				privateIP
			}
			machines {
				nodes {
                    state
					id
					region
					ips {
						nodes {
							kind
							family
							ip
						}
					}
				}
			}
		}
	}
	`
	resp, err := gql.AgentGetInstances(ctx, gqlClient, appName)
	if err != nil {
		terminal.Debugf("gql.AgentGetInstances() error: %v\n", err)

		return instancesResult{nil, err}
	}
	if resp.App.Organization.Slug != orgSlug {
		return instancesResult{nil, fmt.Errorf("could not find app %s in org %s", appName, orgSlug)}
	}
	result := &Instances{
		Labels:    make([]string, 0),
		Addresses: make([]string, 0),
	}
	for _, alloc := range resp.App.Allocations {
		ip := net.ParseIP(alloc.PrivateIP)
		if ip != nil {
			result.Addresses = append(result.Addresses, ip.String())
			result.Labels = append(result.Labels, fmt.Sprintf("%s.%s.internal", alloc.Region, appName))
		}
	}
	for _, machine := range resp.App.Machines.Nodes {
		if machine.State != "started" {
			continue
		}
		for _, machineIp := range machine.Ips.Nodes {
			if machineIp.Kind == "privatenet" && machineIp.Family == "v6" {
				ip := net.ParseIP(machineIp.Ip)
				result.Addresses = append(result.Addresses, ip.String())
				result.Labels = append(result.Labels, fmt.Sprintf("%s.%s.internal", machine.Region, appName))
			}
		}
	}
	if len(result.Addresses) > 1 {
		for i, addr := range result.Addresses {
			result.Labels[i] = fmt.Sprintf("%s (%s)", result.Labels[i], addr)
		}
	}
	terminal.Debugf("gqlGetInstances() result: %v\n", result)

	return instancesResult{result, nil}
}

func unmarshal(dst any, data []byte) (err error) {
	src := bytes.NewReader(extractOK(data))

	dec := json.NewDecoder(src)
	if err = dec.Decode(dst); err != nil {
		err = fmt.Errorf("failed decoding response: %w", err)
	}

	return
}

// Dialer establishes a connection to the wireguard agent and return a dialier
// for use in subsequent actions, such as running ssh commands or opening proxies
func (c *Client) Dialer(ctx context.Context, slug, network string) (d Dialer, err error) {
	var er *EstablishResponse
	if er, err = c.Establish(ctx, slug, network); err == nil {
		d = &dialer{
			slug:    tunnelOrg(er.WireGuardState, slug),
			network: network,
			client:  c,
			state:   er.WireGuardState,
			config:  er.TunnelConfig,
		}
	}

	return
}

// ConnectToTunnel is a convenience method for connect to a wireguard tunnel
// and returning a Dialer. Only suitable for use in the new CLI commands.
func (c *Client) ConnectToTunnel(ctx context.Context, slug, network string, silent bool) (d Dialer, err error) {
	io := iostreams.FromContext(ctx)

	dialer, err := c.Dialer(ctx, slug, network)
	if err != nil {
		return nil, err
	}
	if !silent {
		io.StartProgressIndicatorMsg(fmt.Sprintf("Opening a wireguard tunnel to %s", slug))
		defer io.StopProgressIndicator()
	}
	if err := c.WaitForTunnel(ctx, tunnelOrg(dialer.State(), slug), network); err != nil {
		return nil, fmt.Errorf("tunnel unavailable for organization %s: %w", slug, err)
	}

	return dialer, err
}

// TODO: refactor to struct
type Dialer interface {
	State() *wg.WireGuardState
	Config() *wg.Config
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
}

type dialer struct {
	slug    string
	network string
	timeout time.Duration

	state  *wg.WireGuardState
	config *wg.Config

	client *Client
}

func (d *dialer) State() *wg.WireGuardState {
	return d.state
}

func (d *dialer) Config() *wg.Config {
	return d.config
}

func (d *dialer) DialContext(ctx context.Context, network, addr string) (conn net.Conn, err error) {
	agentCtx, finishAgent := tracing.StartSSHPhase(ctx, "agent_connect")
	conn, err = d.client.dialContext(agentCtx)
	finishAgent(err)
	if err != nil {
		return
	}
	_, finishTunnel := tracing.StartSSHPhase(ctx, "tunnel_connect")
	defer func() { finishTunnel(err) }()
	defer func() {
		if err != nil {
			_ = conn.Close()
		}
	}()

	c := make(chan error, 1)
	go func() {
		timeout := strconv.FormatInt(int64(d.timeout), 10)
		if err := proto.Write(conn, "connect", d.slug, addr, timeout, d.network); err != nil {
			c <- err

			return
		}

		data, err := proto.Read(conn)
		if err != nil {
			c <- err

			return
		}

		switch {
		default:
			c <- errInvalidResponse(data)
		case string(data) == "ok":
			close(c)
		case isError(data):
			c <- extractError(data)
		}
	}()

	select {
	case <-ctx.Done():
		err = ctx.Err()
	case err = <-c:
	}

	return
}

// Pinger wraps a connection to the flyctl agent over which ICMP
// requests and replies are written. There's a simple protocol
// for encapsulating requests and responses; drive it with the Pinger
// member functions. Pinger implements most of net.PacketConn but is
// not really intended as such.
type Pinger struct {
	c   net.Conn
	err error
}

// Pinger creates a Pinger struct. It does this by first ensuring
// a WireGuard session exists for the specified org, and then
// opening an additional connection to the agent, which is upgraded
// to a Pinger connection by sending the "ping6" command. Call "Close"
// on a Pinger when you're done pinging things.
func (c *Client) Pinger(ctx context.Context, slug, network string) (p *Pinger, err error) {
	established, err := c.Establish(ctx, slug, network)
	if err != nil {
		return nil, fmt.Errorf("pinger: %w", err)
	}

	conn, err := c.dialContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("pinger: %w", err)
	}

	if err = proto.Write(conn, "ping6", tunnelOrg(established.WireGuardState, slug)); err != nil {
		return nil, fmt.Errorf("pinger: %w", err)
	}

	return &Pinger{c: conn}, nil
}

func (p *Pinger) SetReadDeadline(t time.Time) error {
	return p.c.SetReadDeadline(t)
}

func (p *Pinger) Close() error {
	return p.c.Close()
}

// Err returns any non-recoverable error seen on this Pinger connection;
// WriteTo and ReadFrom on a Pinger will not function if Err returns
// non-nil.
func (p *Pinger) Err() error {
	return p.err
}

// WriteTo writes an ICMP message, including headers, to the specified
// address. `addr` should always be an IPv6 net.IPAddr beginning with
// `fdaa` --- you cannot ping random hosts on the Internet with this
// interface. See golang/x/net/icmp for message construction details;
// this interface uses gVisor netstack, which is fussy about ICMP,
// and will only allow icmp.Echo messages with a code of 0.
//
// Pinger runs a trivial protocol to encapsulate ICMP messages over
// agent connections: each message is a 16-byte IPv6 address, followed
// by an NBO u16 length, followed by the ICMP message bytes, which
// again must begin with an ICMP header. Checksums are performed by
// netstack; don't bother with them.
func (p *Pinger) WriteTo(buf []byte, addr net.Addr) (int64, error) {
	if p.err != nil {
		return 0, p.err
	}

	if len(buf) >= 1500 {
		return 0, fmt.Errorf("icmp write: too large (>=1500 bytes)")
	}

	var v6addr net.IP

	ipaddr, ok := addr.(*net.IPAddr)
	if ok {
		v6addr = ipaddr.IP.To16()
	}

	if !ok || v6addr == nil {
		return 0, fmt.Errorf("icmp write: bad address type")
	}

	_, err := p.c.Write([]byte(v6addr))
	if err != nil {
		p.err = fmt.Errorf("icmp write: address: %w", err)

		return 0, p.err
	}

	lbuf := make([]byte, 2)
	binary.BigEndian.PutUint16(lbuf, uint16(len(buf)))

	_, err = p.c.Write(lbuf)
	if err != nil {
		p.err = fmt.Errorf("icmp write: length: %w", err)

		return 0, p.err
	}

	_, err = p.c.Write(buf)
	if err != nil {
		p.err = fmt.Errorf("icmp write: payload: %w", err)

		return 0, p.err
	}

	return int64(len(buf)), nil
}

// ReadFrom reads an ICMP message from a Pinger, using the same
// protocol as WriteTo. Call `SetReadDeadline` to poll this
// interface while watching channels or whatever.
func (p *Pinger) ReadFrom(buf []byte) (int64, net.Addr, error) {
	if p.err != nil {
		return 0, nil, p.err
	}

	lbuf := make([]byte, 2)
	v6buf := make([]byte, 16)

	_, err := io.ReadFull(p.c, v6buf)
	if err != nil {
		// common case: read deadline set, this is just
		// a timeout, we don't want to close the pinger

		if !errors.Is(err, os.ErrDeadlineExceeded) {
			p.err = fmt.Errorf("icmp read: addr: %w", err)

			return 0, nil, p.err
		}

		return 0, nil, err
	}

	_, err = io.ReadFull(p.c, lbuf)
	if err != nil {
		p.err = fmt.Errorf("icmp read: length: %w", err)

		return 0, nil, p.err
	}

	paylen := binary.BigEndian.Uint16(lbuf)
	inbuf := make([]byte, paylen)

	_, err = io.ReadFull(p.c, inbuf)
	if err != nil {
		p.err = fmt.Errorf("icmp read: payload: %w", err)

		return 0, nil, p.err
	}

	// burning a copy just so i don't have to think about what
	// happens if you try to read 1 byte of a 1000-byte ping

	copy(buf, inbuf)

	return int64(paylen), &net.IPAddr{IP: net.IP(v6buf)}, nil
}
