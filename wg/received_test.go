package wg

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseReceivedBytes(t *testing.T) {
	n, ok := parseReceivedBytes("private_key=abc\npublic_key=def\nrx_bytes=120\ntx_bytes=7\npublic_key=ghi\nrx_bytes=30\n")
	require.True(t, ok)
	require.EqualValues(t, 150, n)

	_, ok = parseReceivedBytes("private_key=abc\n")
	require.False(t, ok, "no peer, no count")

	_, ok = parseReceivedBytes("rx_bytes=lots\n")
	require.False(t, ok)
}

func TestReceivedBytesOfAClosedTunnel(t *testing.T) {
	_, ok := (&Tunnel{}).ReceivedBytes()
	require.False(t, ok)
}
