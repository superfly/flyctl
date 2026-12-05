package proxy

import (
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestListenAddr(t *testing.T) {
	for bind, want := range map[string]string{
		"":          "127.0.0.1:4280", // loopback, not every interface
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

func TestDisplayAddr(t *testing.T) {
	for addr, want := range map[string]string{
		"127.0.0.1:16380": "127.0.0.1:16380",
		"[::1]:16380":     "[::1]:16380",
		"0.0.0.0:16380":   "localhost:16380",
		"[::]:16380":      "localhost:16380",
		"10.0.0.5:16380":  "10.0.0.5:16380",
	} {
		tcp, err := net.ResolveTCPAddr("tcp", addr)
		require.NoError(t, err)
		require.Equal(t, want, displayAddr(tcp), "addr %s", addr)
	}
}
