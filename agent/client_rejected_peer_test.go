//go:build !windows

package agent

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/agent/internal/proto"
	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/wg"
)

// rebuildingAgent answers establish with a peer on heldIP and reestablish
// with one on freshIP, and records every request.
func rebuildingAgent(t *testing.T, heldIP, freshIP string) (*Client, <-chan string) {
	t.Helper()

	dir, err := os.MkdirTemp("", "rp-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	listener, err := net.Listen("unix", filepath.Join(dir, "agent.sock"))
	require.NoError(t, err)

	requests := make(chan string, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			func() {
				defer conn.Close()
				defer io.Copy(io.Discard, conn)
				conn.SetDeadline(time.Now().Add(5 * time.Second))

				packet, err := proto.Read(conn)
				if err == nil && strings.HasPrefix(string(packet), "set-token ") {
					if err = proto.Write(conn, "ok"); err == nil {
						packet, err = proto.Read(conn)
					}
				}
				if err != nil {
					t.Error(err)
					return
				}
				requests <- string(packet)

				var reply any
				switch verb, _, _ := strings.Cut(string(packet), " "); verb {
				case "ping":
					reply = PingResponse{Version: buildinfo.Version().String()}
				case "establish":
					reply = EstablishResponse{WireGuardState: &wg.WireGuardState{Org: "acme", Peer: fly.CreatedWireGuardPeer{Peerip: heldIP}}}
				case "reestablish":
					reply = EstablishResponse{WireGuardState: &wg.WireGuardState{Org: "acme", Peer: fly.CreatedWireGuardPeer{Peerip: freshIP}}}
				}
				body, err := json.Marshal(reply)
				if err != nil {
					t.Error(err)
					return
				}
				if err := proto.Write(conn, "ok", string(body)); err != nil {
					t.Error(err)
				}
			}()
		}
	}()
	t.Cleanup(func() { listener.Close(); <-done })

	return newClient("unix", listener.Addr().String()), requests
}

func TestCommandGetsAFreshTunnelWhenWebRemovedThePeer(t *testing.T) {
	c, requests := rebuildingAgent(t, "fdaa::dead", "fdaa::f00d")
	t.Setenv(SocketPathEnvKey, c.address)
	t.Chdir(t.TempDir())
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set(flyctl.ConfigWireGuardState, wg.States{
		"acme": {Org: "acme", Peer: fly.CreatedWireGuardPeer{Peerip: "fdaa::dead"}},
	})
	ctx := state.WithConfigDirectory(context.Background(), t.TempDir())
	ctx = config.NewContext(ctx, &config.Config{Tokens: tokens.Parse("fo1_a")})
	web := &mock.Client{ValidateWireGuardPeersFunc: func(_ context.Context, peerIPs []string) ([]string, error) {
		return peerIPs, nil
	}}

	client, err := Establish(ctx, web)
	require.NoError(t, err)
	d, err := client.Dialer(ctx, "acme", "")
	require.NoError(t, err)

	require.Equal(t, "fdaa::f00d", d.State().Peer.Peerip)
	require.Equal(t, "ping", <-requests)
	require.Equal(t, "establish acme ", <-requests)
	require.Equal(t, "reestablish acme ", <-requests)
}

func TestEstablishRebuildsATunnelOnARejectedPeer(t *testing.T) {
	ctx := config.NewContext(context.Background(), &config.Config{Tokens: tokens.Parse("fo1_a")})

	t.Run("web rejected the peer the agent holds", func(t *testing.T) {
		c, requests := rebuildingAgent(t, "fdaa::dead", "fdaa::f00d")
		c.rejectedPeerIPs = []string{"fdaa::dead"}

		d, err := c.Dialer(ctx, "acme", "")

		require.NoError(t, err)
		require.Equal(t, "fdaa::f00d", d.State().Peer.Peerip)
		require.Equal(t, "establish acme ", <-requests)
		require.Equal(t, "reestablish acme ", <-requests)
	})

	t.Run("web rejected some other peer", func(t *testing.T) {
		c, requests := rebuildingAgent(t, "fdaa::a", "fdaa::f00d")
		c.rejectedPeerIPs = []string{"fdaa::dead"}

		d, err := c.Dialer(ctx, "acme", "")

		require.NoError(t, err)
		require.Equal(t, "fdaa::a", d.State().Peer.Peerip)
		require.Equal(t, "establish acme ", <-requests)
		require.Empty(t, requests)
	})
}
