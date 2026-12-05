package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/ip"
)

type ConnectParams struct {
	AppName          string
	OrganizationSlug string
	Dialer           agent.Dialer
	BindAddr         string
	Ports            []string
	RemoteHost       string
	PromptInstance   bool
	DisableSpinner   bool
	Network          string
}

// Binds to a local port and runs a proxy to a remote address over Wireguard.
// Blocks until context is cancelled.
func Connect(ctx context.Context, p *ConnectParams) (err error) {
	server, err := NewServer(ctx, p)
	if err != nil {
		return err
	}

	return server.ProxyServer(ctx)
}

// Binds to a local port and then starts a goroutine to run a proxy to a remote
// address over Wireguard. Proxy runs until context is cancelled.
// Blocks only until local listener is bound and ready to accept connections.
func Start(ctx context.Context, p *ConnectParams) error {
	server, err := NewServer(ctx, p)
	if err != nil {
		return err
	}

	// currently ignores any error returned by ProxyServer
	// TODO return a channel to caller for async error notification
	go server.ProxyServer(ctx)

	return nil
}

func NewServer(ctx context.Context, p *ConnectParams) (*Server, error) {
	var (
		io            = iostreams.FromContext(ctx)
		client        = flyutil.ClientFromContext(ctx)
		orgSlug       = p.OrganizationSlug
		localBindAddr = p.BindAddr
		localPort     = p.Ports[0]
		remotePort    = localPort
		remoteAddr    string
	)

	if len(p.Ports) > 1 {
		remotePort = p.Ports[1]
	}

	agentclient, err := agent.Establish(ctx, client)
	if err != nil {
		return nil, err
	}

	// Prompt for a specific instance and set it as the remote target
	if p.PromptInstance {
		instance, err := selectInstance(ctx, p.OrganizationSlug, p.AppName, agentclient)
		if err != nil {
			return nil, err
		}

		remoteAddr = fmt.Sprintf("[%s]:%s", instance, remotePort)
	}

	if remoteAddr == "" && p.RemoteHost != "" {

		// If a host is specified that isn't an IpV6 address, assume it's a DNS entry and wait for that
		// entry to resolve
		if !ip.IsV6(p.RemoteHost) {
			if err := agentclient.WaitForDNS(ctx, p.Dialer, orgSlug, p.RemoteHost, p.Network); err != nil {
				return nil, fmt.Errorf("%s: %w", p.RemoteHost, err)
			}
		}

		remoteAddr = fmt.Sprintf("[%s]:%s", p.RemoteHost, remotePort)
	}

	var (
		listener  net.Listener
		shownAddr string
	)

	if _, err := strconv.Atoi(localPort); err == nil {
		// just numbers
		addr, err := net.ResolveTCPAddr("tcp", listenAddr(localBindAddr, localPort))
		if err != nil {
			return nil, err
		}

		listener, err = net.ListenTCP("tcp", addr)
		if err != nil {
			// CheckLocalPort can pass while a proxy started moments earlier
			// is still opening its tunnel and has yet to bind.
			return nil, portInUseError(addr.String(), "another local port", err)
		}

		shownAddr = displayAddr(listener.Addr().(*net.TCPAddr))
	} else {
		// probably a unix path
		addr, err := net.ResolveUnixAddr("unix", localPort)
		if err != nil {
			return nil, err
		}

		listener, err = net.ListenUnix("unix", addr)
		if err != nil {
			return nil, err
		}

		shownAddr = localPort
	}

	fmt.Fprintf(io.Out, "Proxying %s to remote %s\n", shownAddr, remoteAddr)

	return &Server{
		Addr:     remoteAddr,
		Listener: listener,
		Dial:     p.Dialer.DialContext,
	}, nil
}

func selectInstance(ctx context.Context, org, app string, c *agent.Client) (instance string, err error) {
	instances, err := c.Instances(ctx, org, app)
	if err != nil {
		return "", fmt.Errorf("look up %s: %w", app, err)
	}

	selected := 0
	if err := prompt.Select(ctx, &selected, "Select instance:", "", instances.Labels...); err != nil {
		return "", fmt.Errorf("selecting instance: %w", err)
	}

	return instances.Addresses[selected], nil
}

// CheckLocalPort reports whether the local port a proxy will listen on is
// free, so a command can fail in under a second, before it looks anything up
// or opens a tunnel. Non-numeric ports (unix socket paths) are not checked.
func CheckLocalPort(bindAddr, port string) error {
	if _, err := strconv.Atoi(port); err != nil || port == "0" {
		return nil
	}

	addr := listenAddr(bindAddr, port)

	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return portInUseError(addr, "another port with --local-port", err)
	}

	return listener.Close()
}

// portInUseError explains a bind error for a taken port and says how to pick
// another; other errors are returned unchanged.
func portInUseError(addr, another string, err error) error {
	if !isAddrInUse(err) {
		return err
	}

	// The net.OpError repeats the address; keep only its cause.
	cause := err
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		cause = opErr.Err
	}

	return fmt.Errorf("%s is already in use, often by a proxy that is still running. Connect through that one, stop it, or choose %s (0 picks a free one): %w", addr, another, cause)
}

// displayAddr is the address to connect to a proxy listening on addr: the
// address itself, since a loopback proxy listens on 127.0.0.1 only and
// "localhost" can resolve to ::1 first; or localhost for a wildcard address.
func displayAddr(addr *net.TCPAddr) string {
	port := strconv.Itoa(addr.Port)
	if addr.IP == nil || addr.IP.IsUnspecified() {
		return net.JoinHostPort("localhost", port)
	}

	return net.JoinHostPort(addr.IP.String(), port)
}

// defaultBindAddr is where a proxy listens when its caller gives no bind
// address: loopback, so the proxy can't be reached from other hosts.
const defaultBindAddr = "127.0.0.1"

// listenAddr joins a bind address and port so that IPv6 addresses work. A
// bracketed address such as [::1] is accepted too, as it was before. An
// empty bind address means loopback, not every interface: callers without a
// --bind-addr flag (fly mpg connect, fly redis connect and fly redis proxy)
// pass one, and their proxies forward to databases.
func listenAddr(bindAddr, port string) string {
	if bindAddr == "" {
		bindAddr = defaultBindAddr
	}

	return net.JoinHostPort(strings.TrimSuffix(strings.TrimPrefix(bindAddr, "["), "]"), port)
}
