package wg

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testTokenPeerIP = "fdaa:0:18:a7b:1:1111:2222:3302"

// testKeypair's public half is 32 random-looking bytes in base64, which is
// all a preshared key is.
func testPresharedKey(t *testing.T) string {
	t.Helper()
	psk, _ := testKeypair(t)

	return psk
}

func pskText(t *testing.T, key *PresharedKey) string {
	t.Helper()
	require.NotNil(t, key)
	text, err := key.MarshalText()
	require.NoError(t, err)

	return string(text)
}

// The auth packet asks for a preshared key, and the provision carries the
// one the gateway returns. A gateway from before them returns none.
func TestTokenExchangePresharedKey(t *testing.T) {
	psk := testPresharedKey(t)

	for name, want := range map[string]string{"gateway with preshared keys": psk, "older gateway": ""} {
		t.Run(name, func(t *testing.T) {
			client, gateway := net.Pipe()
			defer client.Close()

			got := fakeGateway(t, gateway, &tokenResult{Type: "ok", PeerIP: testTokenPeerIP, PSK: want})

			prov, err := tokenExchange(client, &TokenAuth{Pubkey: "CLIENT_PUBKEY", OrgSlug: "personal"}, "FlyV1 fm2_test")
			require.NoError(t, err)
			assert.Equal(t, want, prov.PresharedKey)
			assert.True(t, (<-got).PSK)
		})
	}
}

func TestTokenExchangeMalformedPresharedKey(t *testing.T) {
	for _, bad := range []string{"not-a-key", "c2hvcnQ="} {
		client, gateway := net.Pipe()

		fakeGateway(t, gateway, &tokenResult{Type: "ok", PeerIP: testTokenPeerIP, PSK: bad})

		_, err := tokenExchange(client, &TokenAuth{}, "FlyV1 fm2_test")
		require.ErrorIs(t, err, ErrMalformedReply)
		assert.NotContains(t, err.Error(), bad)

		client.Close()
	}
}

// A provision with another preshared key isn't the same one: the device has
// to be rebuilt to match the gateway.
func TestTokenProvisionSamePresharedKey(t *testing.T) {
	psk := testPresharedKey(t)
	a := &TokenProvision{GatewayPubkey: "gw", PeerIP: testTokenPeerIP, DNS: "fdaa:0:18::3", PresharedKey: psk}

	b := *a
	b.ExpiresAt, b.Direct = time.Now(), "192.0.2.10"
	assert.True(t, a.same(&b))

	b.PresharedKey = testPresharedKey(t)
	assert.False(t, a.same(&b))

	b.PresharedKey = ""
	assert.False(t, a.same(&b))
}

func TestApplyProvisionPresharedKey(t *testing.T) {
	psk := testPresharedKey(t)
	gw, _ := testKeypair(t)
	pub, priv := testKeypair(t)
	state := &WireGuardState{Org: "test-org", LocalPublic: pub, LocalPrivate: priv}

	prov := &TokenProvision{GatewayPubkey: gw, PeerIP: testTokenPeerIP, DNS: "fdaa:0:18::3", PresharedKey: psk}
	applyProvision(state, "gateway.example", prov)
	assert.Equal(t, psk, pskText(t, tokenTunnelConfig(state, prov).PresharedKey))

	// re-provisioned by a gateway that gives none: the old key must go
	prov.PresharedKey = ""
	applyProvision(state, "gateway.example", prov)
	assert.Empty(t, state.PresharedKey)
	assert.Nil(t, tokenTunnelConfig(state, prov).PresharedKey)
}

// End to end against a fake gateway: the tunnel's device is configured with
// the key the gateway returned, and with the next gateway's after a
// reconnect that lands elsewhere.
func TestConnectTokenPresharedKey(t *testing.T) {
	gw1, _ := testKeypair(t)
	gw2, _ := testKeypair(t)
	psk1, psk2 := testPresharedKey(t), testPresharedKey(t)

	const peerB = "fdaa:0:18:c9d:2:3333:4444:5502"

	gateway := newFakeTokenGateway(t, []string{gw1, gw2}, []tokenResult{
		{Type: "ok", PeerIP: testTokenPeerIP, DNS: "fdaa:0:18::3", ExpiresAt: time.Now().Add(time.Hour).Unix(), PSK: psk1},
		{Type: "ok", PeerIP: peerB, DNS: "fdaa:0:18::3", ExpiresAt: time.Now().Add(time.Hour).Unix(), PSK: psk2},
	})

	pub, priv := testKeypair(t)
	state := &WireGuardState{Org: "test-org", LocalPublic: pub, LocalPrivate: priv}

	tunnel, err := ConnectToken(context.Background(), state, gateway.endpoint(), &TokenAuth{
		Token:   func() string { return "FlyV1 fm2_test" },
		OrgSlug: "test-org",
	}, false)
	require.NoError(t, err)
	defer tunnel.Close()

	<-gateway.ready

	st, cfg := tunnel.StateAndConfig()
	assert.Equal(t, psk1, st.PresharedKey)
	assert.Equal(t, psk1, pskText(t, cfg.PresharedKey))

	gateway.drop(0)
	<-gateway.ready

	waitFor(t, "tunnel rebuild", func() bool {
		st, _ := tunnel.StateAndConfig()

		return st.Peer.Peerip == peerB
	})

	st, cfg = tunnel.StateAndConfig()
	assert.Equal(t, psk2, st.PresharedKey)
	assert.Equal(t, psk2, pskText(t, cfg.PresharedKey))
}
