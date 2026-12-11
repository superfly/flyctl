package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"

	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/wireguard"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/ip"
)

const (
	ReadyAddressEnvKey = "FLYCTL_INTERNAL_PROXY_READY_ADDRESS"
	ReadyAddressPrefix = "FLYCTL_PROXY_READY="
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
	ReadyWriter      io.Writer
	establishAgent   func(context.Context, wireguard.WebClient) (*agent.Client, error)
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
	_, err := StartListener(ctx, p)

	return err
}

// StartListener is Start that also returns the local address the proxy
// listens on, so a caller that asked for port "0" learns which free port it
// got.
func StartListener(ctx context.Context, p *ConnectParams) (net.Addr, error) {
	server, err := NewServer(ctx, p)
	if err != nil {
		return nil, err
	}

	// currently ignores any error returned by ProxyServer
	// TODO return a channel to caller for async error notification
	go server.ProxyServer(ctx)

	return server.Listener.Addr(), nil
}

// StartListenerOrFree is StartListener, except that when the local port is
// taken by the time it binds, it binds a free port instead. PortOrFree only
// checks the port: two commands that check it at once both see it free, and
// the second would otherwise fail seconds later, after its tunnel is up.
func StartListenerOrFree(ctx context.Context, p *ConnectParams) (net.Addr, error) {
	return startOrFree(ctx, p, StartListener)
}

func startOrFree(ctx context.Context, p *ConnectParams, start func(context.Context, *ConnectParams) (net.Addr, error)) (net.Addr, error) {
	addr, err := start(ctx, p)
	if err == nil || !isAddrInUse(err) || len(p.Ports) == 0 || p.Ports[0] == "0" {
		return addr, err
	}

	free := *p
	free.Ports = append([]string{"0"}, p.Ports[1:]...)

	return start(ctx, &free)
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

	establishAgent := p.establishAgent
	if establishAgent == nil {
		establishAgent = agent.Establish
	}
	agentclient, err := establishAgent(ctx, client)
	if err != nil {
		return nil, tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorWireGuardAgent)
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
				err = fmt.Errorf("%s: %w", p.RemoteHost, err)

				return nil, tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorProxyTargetDNS)
			}
		}

		remoteAddr = fmt.Sprintf("[%s]:%s", p.RemoteHost, remotePort)
	}

	var listener net.Listener

	if _, err := strconv.Atoi(localPort); err == nil {
		// just numbers
		addr, err := net.ResolveTCPAddr("tcp", listenAddr(localBindAddr, localPort))
		if err != nil {
			return nil, tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorProxyListenerSetup)
		}

		listener, err = net.ListenTCP("tcp", addr)
		if err != nil {
			// CheckLocalPort can pass while a proxy started moments earlier
			// is still opening its tunnel and has yet to bind.
			err = portInUseError(addr.String(), "another local port", err)

			return nil, tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorProxyListenerSetup)
		}

		if localPort == "0" {
			localPort = strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
		}
	} else {
		// probably a unix path
		addr, err := net.ResolveUnixAddr("unix", localPort)
		if err != nil {
			return nil, tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorProxyListenerSetup)
		}

		listener, err = net.ListenUnix("unix", addr)
		if err != nil {
			return nil, tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorProxyListenerSetup)
		}
	}

	if p.ReadyWriter != nil {
		if _, err := fmt.Fprintln(p.ReadyWriter, ReadyAddressPrefix+listener.Addr().String()); err != nil {
			_ = listener.Close()

			return nil, fmt.Errorf("reporting proxy listener address: %w", err)
		}
	} else {
		fmt.Fprintf(io.Out, "Proxying localhost:%s to remote %s\n", localPort, remoteAddr)
	}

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

// PortOrFree returns port when nothing listens on it, and otherwise "0",
// which picks a free port. It checks 127.0.0.1 as well as every interface:
// macOS and Windows let 127.0.0.1:N and *:N be bound at once, and a client
// connecting to localhost:N could then reach the other listener. A process
// can still take the port between this check and the bind:
// StartListenerOrFree then binds a free port instead.
func PortOrFree(port string) string {
	if CheckLocalPort("127.0.0.1", port) == nil && CheckLocalPort("", port) == nil {
		return port
	}

	return "0"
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

// listenAddr joins a bind address and port so that IPv6 addresses work. A
// bracketed address such as [::1] is accepted too, as it was before.
func listenAddr(bindAddr, port string) string {
	return net.JoinHostPort(strings.TrimSuffix(strings.TrimPrefix(bindAddr, "["), "]"), port)
}
