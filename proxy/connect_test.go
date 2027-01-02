package proxy

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/wireguard"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/wg"
)

type testDialer struct{}

func (testDialer) State() *wg.WireGuardState { return nil }
func (testDialer) Config() *wg.Config        { return nil }
func (testDialer) DialContext(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("not implemented")
}

func TestNewServerReportsOwnedEphemeralPort(t *testing.T) {
	var ready bytes.Buffer
	ctx := iostreams.NewContext(t.Context(), &iostreams.IOStreams{Out: &ready, ErrOut: &ready})
	server, err := NewServer(ctx, &ConnectParams{
		BindAddr:    "127.0.0.1",
		Ports:       []string{"0", "5432"},
		Dialer:      testDialer{},
		ReadyWriter: &ready,
		establishAgent: func(context.Context, wireguard.WebClient) (*agent.Client, error) {
			return &agent.Client{}, nil
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { server.Listener.Close() })

	reported, ok := strings.CutPrefix(strings.TrimSpace(ready.String()), ReadyAddressPrefix)
	require.True(t, ok, "readiness response = %q", ready.String())
	require.Equal(t, server.Listener.Addr().String(), reported)

	second, err := net.Listen("tcp", reported)
	if second != nil {
		second.Close()
	}
	require.Error(t, err, "reported port was not owned by the proxy listener")
}

func TestListenAddr(t *testing.T) {
	for bind, want := range map[string]string{
		"":          ":4280",
		"127.0.0.1": "127.0.0.1:4280",
		"0.0.0.0":   "0.0.0.0:4280",
		"::1":       "[::1]:4280",
		"[::1]":     "[::1]:4280", // already worked; keep it working
		"::":        "[::]:4280",
		"localhost": "localhost:4280",
	} {
		got := listenAddr(bind, "4280")
		require.Equal(t, want, got, "bind %q", bind)
		_, err := net.ResolveTCPAddr("tcp", got)
		require.NoError(t, err, "bind %q", bind)
	}
}

func TestCheckLocalPort(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { held.Close() })

	_, port, err := net.SplitHostPort(held.Addr().String())
	require.NoError(t, err)

	err = CheckLocalPort("127.0.0.1", port)
	require.ErrorContains(t, err, "already in use")
	require.ErrorContains(t, err, "--local-port")
	require.Equal(t, 1, strings.Count(err.Error(), port), "names the address once: %s", err)
	require.True(t, isAddrInUse(err), "keeps the cause for errors.Is")

	// NewServer, which binds after the check, explains it the same way.
	require.ErrorContains(t, portInUseError("127.0.0.1:"+port, "another local port", mustBind(t, port)), "choose another local port")
	other := errors.New("boom")
	require.Same(t, other, portInUseError("x", "y", other), "other errors pass through")

	require.NoError(t, CheckLocalPort("127.0.0.1", "0"), "0 picks a free port")
	require.NoError(t, CheckLocalPort("127.0.0.1", "/tmp/pg.sock"), "unix socket paths are not checked")
}

// mustBind returns the error from binding a port that is already held.
func mustBind(t *testing.T, port string) error {
	t.Helper()

	l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
	if err == nil {
		l.Close()
		t.Fatalf("port %s was free", port)
	}

	return err
}

func TestPortOrFree(t *testing.T) {
	// Another process can take a port between closing it and checking it, so
	// try a few: one that stays free must be kept.
	kept := false
	for range 10 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		_, port, err := net.SplitHostPort(l.Addr().String())
		require.NoError(t, err)
		require.NoError(t, l.Close())

		if kept = PortOrFree(port) == port; kept {
			break
		}
	}
	require.True(t, kept, "a free port is kept")

	for _, tc := range []struct{ name, addr string }{
		// fly mpg proxy's default.
		{"taken on 127.0.0.1", "127.0.0.1:0"},
		// A proxy on every interface, such as fly mpg connect's own.
		{"taken on every interface", ":0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Let the OS pick a port it can bind. macOS can hand out a port on
			// 127.0.0.1 that another process holds on every interface.
			held, err := net.Listen("tcp", tc.addr)
			require.NoError(t, err)
			defer held.Close()
			_, port, err := net.SplitHostPort(held.Addr().String())
			require.NoError(t, err)

			require.Equal(t, "0", PortOrFree(port))
		})
	}
}

// Ensure a typed listener error preserves address-in-use detection and retry behavior.
func TestStartOrFree(t *testing.T) {
	inUse := func() error {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer l.Close()

		_, err = net.Listen("tcp", l.Addr().String())
		require.Error(t, err)

		return tracing.WithWorkflowErrorFallback(portInUseError(l.Addr().String(), "another local port", err), tracing.WorkflowErrorProxyListenerSetup)
	}()
	freeAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 54321}

	t.Run("taken port retries with a free one", func(t *testing.T) {
		var ports [][]string
		p := &ConnectParams{Ports: []string{"16380", "5432"}}
		addr, err := startOrFree(context.Background(), p, func(_ context.Context, p *ConnectParams) (net.Addr, error) {
			ports = append(ports, p.Ports)
			if p.Ports[0] == "16380" {
				return nil, inUse
			}

			return freeAddr, nil
		})
		require.NoError(t, err)
		require.Equal(t, freeAddr, addr)
		require.Equal(t, [][]string{{"16380", "5432"}, {"0", "5432"}}, ports, "keeps the remote port")
		require.Equal(t, []string{"16380", "5432"}, p.Ports, "caller's params unchanged")
	})

	t.Run("other errors and port 0 don't retry", func(t *testing.T) {
		for _, tt := range []struct {
			port string
			err  error
		}{
			{"16380", errors.New("tunnel unavailable")},
			{"0", inUse},
		} {
			calls := 0
			_, err := startOrFree(context.Background(), &ConnectParams{Ports: []string{tt.port, "5432"}}, func(context.Context, *ConnectParams) (net.Addr, error) {
				calls++

				return nil, tt.err
			})
			require.ErrorIs(t, err, tt.err)
			require.Equal(t, 1, calls, "port %s", tt.port)
		}
	})
}
