package sprites

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	sprites "github.com/superfly/sprites-go"

	"github.com/superfly/flyctl/iostreams"
)

// execBridgeScript connects to host $1, port $2, with bash's /dev/tcp and
// relays the connection over the command's stdin and stdout. Sprites 2 has no
// proxy endpoint, and its image has bash but not socat or nc.
//
// It writes one "." once connected, so a refused connection is told apart
// from one that closes straight away. Either side ending, stdin or the
// connection, ends it, and so does SIGTERM.
const execBridgeScript = `exec 3<>"/dev/tcp/$1/$2" || exit 1
printf .
exec 4<&0
trap 'kill $(jobs -p) 2>/dev/null; exit' TERM
cat <&4 >&3 &
cat <&3 &
wait -n
kill $(jobs -p) 2>/dev/null`

// bridgeGrace is how long a bridge gets to end once its stdin closes, and
// how long the kill request that follows may take.
const bridgeGrace = 5 * time.Second

// dialFunc connects to addr, [host]:port, in a sprite.
type dialFunc func(ctx context.Context, addr string) (io.ReadWriteCloser, error)

// onSprites2 reports whether sprite runs on Sprites 2. A failed lookup
// counts as Sprites 1, whose proxy endpoint then reports its own error.
func onSprites2(ctx context.Context, s *session, sprite *sprites.Sprite) bool {
	backend, err := s.spriteBackend(ctx, sprite.Name())
	return err == nil && backend == "sprites_2"
}

// spriteDialer returns how to connect to ports in sprite: through the proxy
// endpoint on Sprites 1, and through a command running execBridgeScript on
// Sprites 2, which has no proxy endpoint.
func spriteDialer(s *session, sprite *sprites.Sprite, sprites2 bool) dialFunc {
	if sprites2 {
		return func(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
			return dialExec(ctx, s, sprite, addr)
		}
	}

	return func(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
		return sprite.ProxySocket(ctx, "tcp", addr)
	}
}

// lazyDialer looks up how to connect to the sprite's ports the first time a
// connection is asked for, so SSH connections that only run commands don't
// wait on the lookup.
type lazyDialer struct {
	s      *session
	sprite *sprites.Sprite
	once   sync.Once
	dial   dialFunc
}

// Dial connects to addr in the sprite with the dialer spriteDialer picks.
func (d *lazyDialer) Dial(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
	d.once.Do(func() { d.dial = spriteDialer(d.s, d.sprite, onSprites2(ctx, d.s, d.sprite)) })

	return d.dial(ctx, addr)
}

// bridgeConn is a connection relayed by a command running execBridgeScript.
//
// Sprites 2 keeps a command running when its exec connection goes, holding
// one of the sprite's exec slots, so ending one takes care: closing stdin
// ends the script, and when that doesn't, as after the connection dropped,
// the kill endpoint signals it by the session ID the command was given.
type bridgeConn struct {
	s      *session
	name   string
	cmd    *sprites.Cmd
	stdin  io.WriteCloser
	stdout io.Reader
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once

	mu        sync.Mutex
	sessionID string
}

// dialExec connects to addr in sprite with a command running
// execBridgeScript. An empty host means the sprite itself.
func dialExec(ctx context.Context, s *session, sprite *sprites.Sprite, addr string) (io.ReadWriteCloser, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}

	if host == "" {
		host = "localhost"
	}

	ctx, cancel := context.WithCancel(ctx)

	cmd := sprite.CommandContext(ctx, "bash", "-c", execBridgeScript, "bridge", host, port)
	c := &bridgeConn{s: s, name: sprite.Name(), cmd: cmd, cancel: cancel, done: make(chan struct{})}
	cmd.TextMessageHandler = c.noteSession

	if c.stdin, err = cmd.StdinPipe(); err != nil {
		cancel()
		return nil, err
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}

	c.stdout = stdout

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}

	// Wait ends stdout once the command exits, so it runs for as long as
	// the connection does.
	go func() {
		defer close(c.done)
		_ = cmd.Wait()
	}()

	ready := make([]byte, 1)
	if _, err := io.ReadFull(stdout, ready); err == nil && ready[0] == '.' {
		return c, nil
	}

	c.end()

	switch {
	case ctx.Err() != nil && cmd.ExitCode() < 0:
		return nil, context.Cause(ctx)
	case cmd.ExitCode() >= 0:
		// The command finished, so its stderr is complete.
		if line, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n"); line != "" {
			return nil, errors.New(strings.TrimPrefix(line, "bridge: "))
		}
	}

	return nil, errors.New("the connection closed before it was made")
}

// noteSession keeps the session ID from the command's session_info message,
// which the kill endpoint needs.
func (c *bridgeConn) noteSession(data []byte) {
	if id := execSessionID(data); id != "" {
		c.mu.Lock()
		c.sessionID = id
		c.mu.Unlock()
	}
}

// execSessionID returns the session ID in an exec text message, if it is the
// session_info message that names one.
func execSessionID(data []byte) string {
	var msg struct {
		Type      string `json:"type"`
		SessionID string `json:"session_id"`
	}

	if json.Unmarshal(data, &msg) != nil || msg.Type != "session_info" {
		return ""
	}

	return msg.SessionID
}

// Read reads what the sprite's side of the connection sent.
func (c *bridgeConn) Read(p []byte) (int, error) { return c.stdout.Read(p) }

// Write sends p to the sprite's side of the connection.
func (c *bridgeConn) Write(p []byte) (int, error) { return c.stdin.Write(p) }

// Close ends the command, which closes the connection in the sprite.
func (c *bridgeConn) Close() error {
	c.once.Do(c.end)
	return nil
}

// end closes stdin, which ends the script. If the command hasn't exited
// within bridgeGrace, or its exec connection went before it did, it asks the
// kill endpoint to signal it. Each wait is bounded, so a stuck connection
// can't hold up the proxy stopping.
func (c *bridgeConn) end() {
	_ = c.stdin.Close()

	if !c.waitDone() || c.cmd.ExitCode() < 0 {
		c.kill()
	}

	c.cancel()
	c.waitDone()
}

// waitDone waits up to bridgeGrace for Wait to return, and reports whether
// it did.
func (c *bridgeConn) waitDone() bool {
	timer := time.NewTimer(bridgeGrace)
	defer timer.Stop()

	select {
	case <-c.done:
		return true
	case <-timer.C:
		return false
	}
}

// kill asks the API to send the command SIGTERM, which the script traps.
func (c *bridgeConn) kill() {
	c.mu.Lock()
	id := c.sessionID
	c.mu.Unlock()

	killExecSession(c.s, c.name, id, "TERM")
}

// killExecSession asks the API to send signal to exec session id in sprite.
// Sprites 2 keeps a session running after its connection goes, holding one of
// the sprite's exec slots, so a command flyctl gives up on has to be ended
// this way. Without a session ID there is nothing to name, and a failed
// request leaves the command to end by itself or be reaped.
func killExecSession(s *session, sprite, id, signal string) {
	if id == "" {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), bridgeGrace)
	defer cancel()

	path := fmt.Sprintf("/v1/sprites/%s/exec/%s/kill?signal=%s", url.PathEscape(sprite), url.PathEscape(id), url.QueryEscape(signal))
	if resp, err := s.request(ctx, http.MethodPost, path); err == nil {
		_ = resp.Body.Close()
	}
}

// proxyPortsExec forwards each local port in mappings to its remote port in
// the sprite, opening a connection with dial for each one accepted, until
// ctx ends. It is proxyPorts for Sprites 2.
func proxyPortsExec(ctx context.Context, sprite *sprites.Sprite, dial dialFunc, mappings []sprites.PortMapping) error {
	ios := iostreams.FromContext(ctx)

	listeners := make([]net.Listener, 0, len(mappings))
	defer func() {
		for _, listener := range listeners {
			_ = listener.Close()
		}
	}()

	for _, mapping := range mappings {
		listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", mapping.LocalPort))
		if err != nil {
			return proxyStartError(err)
		}

		listeners = append(listeners, listener)
	}

	var wg sync.WaitGroup
	defer wg.Wait()

	for i, listener := range listeners {
		addr := fmt.Sprintf(":%d", mappings[i].RemotePort)

		wg.Add(1)
		go func() {
			defer wg.Done()
			acceptForwards(ctx, listener, dial, addr)
		}()

		fmt.Fprintf(ios.Out, "Forwarding %s -> %s port %d\n", listener.Addr(), sprite.Name(), mappings[i].RemotePort)
	}

	fmt.Fprintln(ios.Out, "Press Ctrl+C to stop.")

	<-ctx.Done()

	for _, listener := range listeners {
		_ = listener.Close()
	}

	return nil
}

// acceptForwards relays each connection listener accepts to addr in the
// sprite until the listener closes.
func acceptForwards(ctx context.Context, listener net.Listener, dial dialFunc, addr string) {
	ios := iostreams.FromContext(ctx)

	var wg sync.WaitGroup
	defer wg.Wait()

	for {
		local, err := listener.Accept()
		if err != nil {
			return
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			defer local.Close() //nolint:errcheck

			remote, err := dial(ctx, addr)
			if err != nil {
				fmt.Fprintf(ios.ErrOut, "Failed to connect to port %s in the sprite: %v\n", strings.TrimPrefix(addr, ":"), err)
				return
			}

			relay(ctx, local, remote)
		}()
	}
}

// relay copies between a and b until either side ends or ctx does, then
// closes both, as the Sprites 1 proxy does.
func relay(ctx context.Context, a, b io.ReadWriteCloser) {
	stop := context.AfterFunc(ctx, func() {
		_ = a.Close()
		_ = b.Close()
	})
	defer stop()

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		_, _ = io.Copy(b, a)
		_ = b.Close()
		_ = a.Close()
	}()

	go func() {
		defer wg.Done()
		_, _ = io.Copy(a, b)
		_ = a.Close()
		_ = b.Close()
	}()

	wg.Wait()
}
