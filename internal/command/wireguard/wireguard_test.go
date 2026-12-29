package wireguard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Khan/genqlient/graphql"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

// createFlagsCtx is a context with the create command's flags at their
// defaults, args parsed over them, and an org lookup that succeeds.
func createFlagsCtx(t *testing.T, args []string) context.Context {
	t.Helper()

	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	fs.Bool("preshared-key", true, "")
	fs.String("network", "", "")
	require.NoError(t, fs.Parse(args))

	ios, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(flag.NewContext(context.Background(), fs), ios)

	return uiexutil.NewContextWithClient(ctx, &mock.UiexClient{})
}

// createCtx is createFlagsCtx plus an API client: createPeer stands in for
// the API's peer creation, with a preshared key (the default) or without.
func createCtx(t *testing.T, args []string, createPeer func() (*fly.CreatedWireGuardPeer, error)) context.Context {
	t.Helper()

	return flyutil.NewContextWithClient(createFlagsCtx(t, args), &mock.Client{
		CreateWireGuardPeerFunc: func(context.Context, string, string, string, string, string) (*fly.CreatedWireGuardPeer, error) {
			return createPeer()
		},
		GenqClientFunc: func() graphql.Client {
			return mock.GraphQLClient(func(_ context.Context, _ *graphql.Request, resp *graphql.Response) error {
				peer, err := createPeer()
				if err != nil {
					return err
				}

				data, err := json.Marshal(map[string]any{"addWireGuardPeer": map[string]any{
					"peerip": peer.Peerip, "endpointip": peer.Endpointip, "pubkey": peer.Pubkey, "presharedKey": testPSK,
				}})
				require.NoError(t, err)

				return json.Unmarshal(data, resp.Data)
			})
		},
	})
}

// The peer's private key exists only in this process. With nowhere to write
// it, the peer must not be created at all.
func TestRunWireguardCreateChecksOutputBeforeCreatingPeer(t *testing.T) {
	created := false
	ctx := createCtx(t, []string{"my-org", "ord", "peer1"}, func() (*fly.CreatedWireGuardPeer, error) {
		created = true
		return &fly.CreatedWireGuardPeer{}, nil
	})

	err := runWireguardCreate(ctx)

	if !prompt.IsNonInteractive(err) {
		t.Fatalf("expected an error naming the file argument, got %v", err)
	}
	if created {
		t.Fatal("created a WireGuard peer whose private key had nowhere to go")
	}
}

// pskCreateCtx is createCtx with the mutation in view: addPeer gets the
// variables sent with addWireGuardPeer and gives the response. Creating a
// peer the old way, without a preshared key, fails the test.
func pskCreateCtx(t *testing.T, args []string, addPeer func(variables string) (string, error)) context.Context {
	t.Helper()

	return flyutil.NewContextWithClient(createFlagsCtx(t, args), &mock.Client{
		CreateWireGuardPeerFunc: func(context.Context, string, string, string, string, string) (*fly.CreatedWireGuardPeer, error) {
			t.Error("created the peer without asking for a preshared key")
			return nil, errors.New("no preshared key")
		},
		GenqClientFunc: func() graphql.Client {
			return mock.GraphQLClient(func(_ context.Context, req *graphql.Request, resp *graphql.Response) error {
				require.Equal(t, "AddWireGuardPeerWithPresharedKey", req.OpName)
				require.Contains(t, req.Query, "psk:true")

				variables, err := json.Marshal(req.Variables)
				require.NoError(t, err)

				data, err := addPeer(string(variables))
				if err != nil {
					return err
				}

				return json.Unmarshal([]byte(data), resp.Data)
			})
		},
	})
}

const testPSK = "ytY4Dvf3ouUdoesdmkb7I2paCt1RgDdninAgM3nH0xw="

// With --preshared-key=false the peer is created as peers always were, and
// its configuration has no PresharedKey.
func TestRunWireguardCreateWithoutPresharedKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "peer1.conf")
	ctx := flyutil.NewContextWithClient(createFlagsCtx(t, []string{"--preshared-key=false", "my-org", "ord", "peer1", path}), &mock.Client{
		CreateWireGuardPeerFunc: func(context.Context, string, string, string, string, string) (*fly.CreatedWireGuardPeer, error) {
			return &fly.CreatedWireGuardPeer{Peerip: "fdaa:0:18:a7b:d6b:0:a:2", Endpointip: "ord1.gateway.6pn.dev", Pubkey: "gatewaypub"}, nil
		},
		GenqClientFunc: func() graphql.Client {
			t.Error("asked for a preshared key")
			return nil
		},
	})

	require.NoError(t, runWireguardCreate(ctx))

	conf, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(conf), "PublicKey = gatewaypub\nAllowedIPs = ")
	require.NotContains(t, string(conf), "PresharedKey")
}

// A preshared key is the default.
func TestRunWireguardCreateWithPresharedKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "peer1.conf")

	var sent string
	ctx := pskCreateCtx(t, []string{"--network", "custom", "my-org", "ord", "peer1", path}, func(variables string) (string, error) {
		sent = variables
		return `{"addWireGuardPeer": {"peerip": "fdaa:0:18:a7b:d6b:0:a:2", "endpointip": "ord1.gateway.6pn.dev",
			"pubkey": "RKAYPljEJiuaELNDdQIEJmQienT9+LRISfIHwH45HAw=", "presharedKey": "` + testPSK + `"}}`, nil
	})

	require.NoError(t, runWireguardCreate(ctx))

	var vars map[string]string
	require.NoError(t, json.Unmarshal([]byte(sent), &vars))
	require.Equal(t, "ord", vars["region"])
	require.Equal(t, "peer1", vars["name"])
	require.Equal(t, "custom", vars["network"])
	require.Contains(t, vars, "organizationId")
	require.NotEmpty(t, vars["pubkey"])

	conf, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(conf), "[Peer]\nPublicKey = RKAYPljEJiuaELNDdQIEJmQienT9+LRISfIHwH45HAw=\nPresharedKey = "+testPSK+"\nAllowedIPs = ")
	require.Contains(t, string(conf), "Endpoint = ord1.gateway.6pn.dev:51820\n")
}

// A peer created without the key it was asked for must not be handed over
// as if it had one.
func TestRunWireguardCreateWithPresharedKeyNeedsTheKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "peer1.conf")
	ctx := pskCreateCtx(t, []string{"my-org", "ord", "peer1", path}, func(string) (string, error) {
		return `{"addWireGuardPeer": {"peerip": "fdaa:0:18:a7b:d6b:0:a:2", "endpointip": "ord1.gateway.6pn.dev",
			"pubkey": "RKAYPljEJiuaELNDdQIEJmQienT9+LRISfIHwH45HAw=", "presharedKey": null}}`, nil
	})

	err := runWireguardCreate(ctx)
	require.ErrorContains(t, err, "no preshared key")
	require.ErrorContains(t, err, "fly wireguard remove")

	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestGenerateWgConfPresharedKey(t *testing.T) {
	peer := &fly.CreatedWireGuardPeer{Peerip: "fdaa:0:18:a7b:d6b:0:a:2", Endpointip: "ord1.gateway.6pn.dev", Pubkey: "gatewaypub"}

	var without, with bytes.Buffer
	generateWgConf(peer, "privkey", "", &without)
	generateWgConf(peer, "privkey", testPSK, &with)

	// Without a key the configuration is what it always was.
	require.Equal(t, `
[Interface]
PrivateKey = privkey
Address = fdaa:0:18:a7b:d6b:0:a:2/120
DNS = fdaa:0:18::3

[Peer]
PublicKey = gatewaypub
AllowedIPs = fdaa:0:18::/48
Endpoint = ord1.gateway.6pn.dev:51820
PersistentKeepalive = 15

`, without.String())

	require.Equal(t,
		strings.Replace(without.String(), "PublicKey = gatewaypub\n", "PublicKey = gatewaypub\nPresharedKey = "+testPSK+"\n", 1),
		with.String())
}

// When the peer can't be created, the file opened for its configuration is
// removed, so a retry can use the same name.
func TestRunWireguardCreateRemovesFileWhenCreateFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "peer1.conf")
	ctx := createCtx(t, []string{"my-org", "ord", "peer1", path}, func() (*fly.CreatedWireGuardPeer, error) {
		return nil, errors.New("api unavailable")
	})

	if err := runWireguardCreate(ctx); err == nil {
		t.Fatal("expected the API error")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("left %s behind after the peer failed to create: %v", path, err)
	}
}
