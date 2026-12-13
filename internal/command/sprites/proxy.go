package sprites

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	sprites "github.com/superfly/sprites-go"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/iostreams"
)

func newProxy() *cobra.Command {
	const (
		short = "Forward local ports to a sprite"

		long = `Forward TCP ports on localhost to ports in a sprite, for as long as the
command runs. This works with any TCP protocol, such as databases or dev
servers. For always-on HTTP access, use the sprite's URL instead: see
'fly sprites url'.

Each argument is a port, forwarded to the same port in the sprite, or
<local>:<remote> to use different ports.

--stdio connects stdin and stdout to a single port in the sprite. --ssh serves
an SSH session with the sprite over stdin and stdout, for use as an OpenSSH
ProxyCommand:

  Host my-sprite
    ProxyCommand fly sprites proxy --ssh -s my-sprite

On Sprites 2 only --ssh is available; forwarding ports and --stdio need
Sprites 1.
`
	)

	cmd := newCommand("proxy [flags] <port|local:remote>...", short, long, runProxy)
	cmd.Example = `  fly sprites proxy 8080
  fly sprites proxy 3001:3000 8081:8080
  fly sprites proxy -W :22
  fly sprites proxy --ssh -s my-sprite`

	flag.Add(cmd,
		flag.String{
			Name:        "stdio",
			Shorthand:   "W",
			Description: "Forward stdin and stdout to [host]:port in the sprite",
		},
		flag.Bool{
			Name:        "ssh",
			Description: "Serve an SSH session with the sprite over stdio, for use as an ssh ProxyCommand",
		},
	)

	return streaming(cmd)
}

func runProxy(ctx context.Context, s *session) error {
	var (
		args  = flag.Args(ctx)
		stdio = flag.GetString(ctx, "stdio")
		ssh   = flag.GetBool(ctx, "ssh")
	)

	switch {
	case ssh && stdio != "":
		return errors.New("--ssh and --stdio cannot be used together")
	case (ssh || stdio != "") && len(args) > 0:
		return errors.New("ports cannot be combined with --ssh or --stdio")
	case !ssh && stdio == "" && len(args) == 0:
		return errors.New("at least one port is required")
	}

	// Parse before resolving the sprite, so a typo fails without a prompt.
	mappings, err := parsePortMappings(args)
	if err != nil {
		return err
	}

	sprite, err := s.sprite(ctx, "")
	if err != nil {
		return err
	}

	// Sprites 2 has no proxy endpoint, so every forwarded connection would
	// fail after the proxy reports it is listening. Say so up front. A failed
	// lookup lets the proxy run and report its own error.
	if !ssh {
		if backend, err := s.spriteBackend(ctx, sprite.Name()); err == nil && backend == "sprites_2" {
			suggestion := "For HTTP, register the port as a service with " +
				"'fly sprites services register <name> --port <port> -- <command>' " +
				"and open the URL 'fly sprites services list' shows for it."
			if strings.HasSuffix(stdio, ":22") {
				suggestion = "For SSH, use 'fly sprites proxy --ssh' as the ProxyCommand instead."
			}

			return flyerr.WithSuggestion(
				fmt.Errorf("proxy is not available for sprite %s, which runs on Sprites 2", sprite.Name()),
				suggestion,
			)
		}
	}

	switch {
	case ssh:
		return proxySSH(ctx, s, sprite)
	case stdio != "":
		return proxyStdio(ctx, sprite, stdio)
	default:
		return proxyPorts(ctx, sprite, mappings)
	}
}

// parsePortMappings parses "port" and "local:remote" arguments.
func parsePortMappings(args []string) ([]sprites.PortMapping, error) {
	mappings := make([]sprites.PortMapping, 0, len(args))

	for _, arg := range args {
		local, remote, split := strings.Cut(arg, ":")
		if !split {
			remote = local
		}

		localPort, err := parsePort(local)
		if err != nil {
			return nil, fmt.Errorf("invalid port mapping %q: %w", arg, err)
		}

		remotePort, err := parsePort(remote)
		if err != nil {
			return nil, fmt.Errorf("invalid port mapping %q: %w", arg, err)
		}

		mappings = append(mappings, sprites.PortMapping{LocalPort: localPort, RemotePort: remotePort})
	}

	return mappings, nil
}

func parsePort(s string) (int, error) {
	port, err := strconv.Atoi(s)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("%q is not a port between 1 and 65535", s)
	}

	return port, nil
}

func proxyPorts(ctx context.Context, sprite *sprites.Sprite, mappings []sprites.PortMapping) error {
	ios := iostreams.FromContext(ctx)

	forwards, err := sprite.ProxyPorts(ctx, mappings)
	if err != nil {
		if errors.Is(err, addrInUseErr) {
			return flyerr.WithSuggestion(
				fmt.Errorf("failed to start proxy: %w", err),
				"A local port is already in use. Stop whatever is using it, including a 'fly sprites exec' or "+
					"'console' that auto-forwarded it, or map a different local port with <local>:<remote>.",
			)
		}

		return fmt.Errorf("failed to start proxy: %w", err)
	}

	defer func() {
		for _, forward := range forwards {
			_ = forward.Close()
		}
	}()

	for i, forward := range forwards {
		fmt.Fprintf(ios.Out, "Forwarding %s -> %s port %d\n", forward.LocalAddr(), sprite.Name(), mappings[i].RemotePort)
	}

	fmt.Fprintln(ios.Out, "Press Ctrl+C to stop.")

	<-ctx.Done()

	return nil
}

// proxyStdio connects stdin and stdout to one address in the sprite.
func proxyStdio(ctx context.Context, sprite *sprites.Sprite, addr string) error {
	ios := iostreams.FromContext(ctx)

	if !strings.Contains(addr, ":") {
		addr = ":" + addr
	}

	conn, err := sprite.ProxySocket(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("failed to connect to %s in sprite %s: %w", addr, sprite.Name(), err)
	}

	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	// The stdin copier is not waited for: it can sit in a read that closing
	// conn does not interrupt, and the remote side closing has to end the
	// session even though stdin is still open. It dies with the process.
	stdinErr := make(chan error, 1)
	go func() {
		_, err := io.Copy(conn, ios.In)
		if err != nil {
			stdinErr <- err
			_ = conn.Close()
		}
	}()

	_, err = io.Copy(ios.Out, conn)
	_ = conn.Close()

	if ctx.Err() != nil {
		return nil
	}

	select {
	case err := <-stdinErr:
		return err
	default:
	}

	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}

	return nil
}
