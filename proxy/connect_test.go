package proxy

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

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

	require.NoError(t, CheckLocalPort("127.0.0.1", "0"), "0 picks a free port")
	require.NoError(t, CheckLocalPort("127.0.0.1", "/tmp/pg.sock"), "unix socket paths are not checked")

	held.Close()
	require.NoError(t, CheckLocalPort("127.0.0.1", port), "a free port passes and is left free")
	again, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
	require.NoError(t, err)
	again.Close()
}
