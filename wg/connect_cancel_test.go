package wg

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/tuntest"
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

// Both the TUN's initial EventUp and the explicit Up must fail.
type failingBind struct {
	conn.Bind
	err error
}

func (b failingBind) Open(uint16) ([]conn.ReceiveFunc, uint16, error) {
	return nil, 0, b.err
}

func TestConfigureDeviceUpFailure(t *testing.T) {
	ctx, tr := WithTunnelTrace(t.Context(), testTraceparent)
	want := errors.New("UDP bind failed")
	bind := failingBind{Bind: conn.NewDefaultBind(), err: want}
	dev := device.NewDevice(tuntest.NewChannelTUN().TUN(), bind, device.NewLogger(device.LogLevelSilent, ""))
	defer dev.Close()
	cfg := cancelTestPeer(t, "127.0.0.1").TunnelConfig()

	err := configureDevice(ctx, dev, cfg, cfg.Endpoint)
	require.True(t, tr.DeviceUp.Failed)
	require.ErrorIs(t, err, want)
}
