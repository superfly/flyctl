package wireguard

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Khan/genqlient/graphql"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/wg"
)

const testPresharedKey = "ytY4Dvf3ouUdoesdmkb7I2paCt1RgDdninAgM3nH0xw="

// addPeerGenq is a mock.Client's GenqClientFunc that answers the mutation
// Create sends: createPeer stands in for the API, and the peer it returns
// comes back with testPresharedKey.
func addPeerGenq(t *testing.T, createPeer func(ctx context.Context, orgID, region, name, pubkey, network string) (*fly.CreatedWireGuardPeer, error)) func() graphql.Client {
	t.Helper()

	return func() graphql.Client {
		return mock.GraphQLClient(func(ctx context.Context, req *graphql.Request, resp *graphql.Response) error {
			require.Equal(t, "AddWireGuardPeerWithPresharedKey", req.OpName)
			require.Contains(t, req.Query, "psk:true")

			raw, err := json.Marshal(req.Variables)
			require.NoError(t, err)
			var v struct{ OrganizationId, Region, Name, Pubkey, Network string }
			require.NoError(t, json.Unmarshal(raw, &v))

			peer, err := createPeer(ctx, v.OrganizationId, v.Region, v.Name, v.Pubkey, v.Network)
			if err != nil {
				return err
			}

			data, err := json.Marshal(map[string]any{"addWireGuardPeer": map[string]any{
				"peerip": peer.Peerip, "endpointip": peer.Endpointip, "pubkey": peer.Pubkey, "presharedKey": testPresharedKey,
			}})
			require.NoError(t, err)

			return json.Unmarshal(data, resp.Data)
		})
	}
}

// The agent's peers get a preshared key, it's saved with the peer, and the
// tunnel is configured with it. A peer saved without one, as older versions
// saved them, is still used as it is.
func TestStateForOrgPresharedKey(t *testing.T) {
	t.Chdir(t.TempDir())
	viper.Reset()
	t.Cleanup(viper.Reset)
	ctx := state.WithConfigDirectory(context.Background(), t.TempDir())

	creates := 0
	client := &mock.Client{
		CreateWireGuardPeerFunc: func(context.Context, string, string, string, string, string) (*fly.CreatedWireGuardPeer, error) {
			t.Error("created a peer without asking for a preshared key")
			return nil, context.Canceled
		},
		GenqClientFunc: addPeerGenq(t, func(context.Context, string, string, string, string, string) (*fly.CreatedWireGuardPeer, error) {
			creates++
			return &fly.CreatedWireGuardPeer{
				Peerip: "fdaa:0:2::100", Endpointip: "iad2.gateway.6pn.dev", Pubkey: "RKAYPljEJiuaELNDdQIEJmQienT9+LRISfIHwH45HAw=",
			}, nil
		}),
	}

	got, err := StateForOrg(ctx, client, "org-id", "demo", "iad", "peer", false, "")
	require.NoError(t, err)
	require.Equal(t, 1, creates)
	require.Equal(t, testPresharedKey, got.PresharedKey)

	cfg := got.TunnelConfig()
	require.NotNil(t, cfg.PresharedKey)
	text, err := cfg.PresharedKey.MarshalText()
	require.NoError(t, err)
	require.Equal(t, testPresharedKey, string(text))

	// saved, and reused without another registration
	saved, err := GetWireGuardState()
	require.NoError(t, err)
	require.Equal(t, testPresharedKey, saved["demo"].PresharedKey)

	again, err := StateForOrg(ctx, client, "org-id", "demo", "iad", "peer", false, "")
	require.NoError(t, err)
	require.Equal(t, 1, creates)
	require.Equal(t, testPresharedKey, again.PresharedKey)

	// a peer from before preshared keys
	old := *got
	old.Org, old.PresharedKey = "older", ""
	require.NoError(t, setWireGuardStateForOrg(ctx, "older", "", &old))

	reused, err := StateForOrg(ctx, client, "org-id", "older", "iad", "peer", false, "")
	require.NoError(t, err)
	require.Equal(t, 1, creates)
	require.Empty(t, reused.PresharedKey)
	require.Nil(t, reused.TunnelConfig().PresharedKey)
}

func TestTunnelConfigRejectsBadPresharedKey(t *testing.T) {
	var key wg.PresharedKey
	require.Error(t, key.UnmarshalText([]byte("nope")))
	require.Error(t, key.UnmarshalText([]byte("c2hvcnQ=")))
	require.NoError(t, key.UnmarshalText([]byte(testPresharedKey)))
	require.Len(t, key.ToHex(), 64)
}
