package mpgutil

import (
	"net"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestListenPort(t *testing.T) {
	// Port "0" picks a free port; ListenPort reports the one picked.
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", ConnectLocalProxyPort))
	require.NoError(t, err)
	defer listener.Close()

	port, err := ListenPort(listener.Addr())
	require.NoError(t, err)
	require.NotEqual(t, "0", port)
	require.Equal(t, strconv.Itoa(listener.Addr().(*net.TCPAddr).Port), port)

	_, err = ListenPort(&net.UnixAddr{Name: "/tmp/proxy.sock", Net: "unix"})
	require.ErrorContains(t, err, "has no port")
}

func TestLocalBindAddr(t *testing.T) {
	require.Equal(t, "127.0.0.1", LocalBindAddr(""))
	require.Equal(t, "0.0.0.0", LocalBindAddr("0.0.0.0"))
	require.Equal(t, "::1", LocalBindAddr("::1"))
}
