package wg

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
)

func cancelTestPeer(t *testing.T, endpoint string) *WireGuardState {
	t.Helper()
	pub, priv := testKeypair(t)
	gw, _ := testKeypair(t)

	return &WireGuardState{LocalPublic: pub, LocalPrivate: priv, Peer: fly.CreatedWireGuardPeer{
		Pubkey: gw, Peerip: "fdaa:1:1::101", Endpointip: endpoint,
	}}
}

func TestConnectCanceledDuringEndpointLookup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx, tr := WithTunnelTrace(ctx, testTraceparent)

	// Keep the resolver blocked until Connect returns. The agent holds
	// its tunnel lock throughout the call.
	original := net.DefaultResolver
	defer func() { net.DefaultResolver = original }()
	release := make(chan struct{})
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		cancel()
		<-release

		return nil, errors.New("lookup released")
	}}

	state := cancelTestPeer(t, "gateway.test.")
	watchdog := time.AfterFunc(2*time.Second, func() { close(release) })
	tunnel, err := Connect(ctx, state)
	if !watchdog.Stop() {
		t.Fatal("Connect waited for DNS after cancellation")
	}
	close(release)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, tunnel)
	require.True(t, tr.EndpointLookup.Failed)
	require.Zero(t, tr.DeviceStart)
}

// Cancel at the first checkpoint after the device comes up.
type cancelAfterUp struct {
	context.Context
	trace  *TunnelTrace
	cancel context.CancelFunc
}

func (c cancelAfterUp) Err() error {
	if !c.trace.DeviceUp.Start.IsZero() {
		c.cancel()
	}

	return c.Context.Err()
}

func TestConnectCanceledDuringDeviceStartup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx, tr := WithTunnelTrace(ctx, testTraceparent)
	tunnel, err := Connect(cancelAfterUp{ctx, tr, cancel}, cancelTestPeer(t, "127.0.0.1"))
	if tunnel != nil {
		defer tunnel.Close()
	}
	require.NotZero(t, tr.DeviceUp.Start)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, tunnel)
	require.True(t, tr.DeviceStart.Failed)
}
