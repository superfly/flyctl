package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/agent/internal/proto"
	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/internal/wireguard"
	"github.com/superfly/flyctl/wg"
)

// Ensure independent sessions only reuse the correct account's tunnel.
// All API and WireGuard endpoints are local test fixtures.
func TestPersonalAccountsUseDistinctTunnels(t *testing.T) {
	ctx, srv := newPersonalServer(t)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var request struct {
			Query     string                `json:"query"`
			Variables struct{ Slug string } `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		if strings.Contains(request.Query, "organization(slug:") {
			account := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer fo1_")
			raw := "personal-" + account
			switch request.Variables.Slug {
			case "personal", raw:
				fmt.Fprintf(w, `{"data":{"organization":{"id":%q,"slug":"personal","rawSlug":%q,"type":"PERSONAL","internalNumericId":"1"}}}`, account, raw)
			case "shared":
				io.WriteString(w, `{"data":{"organization":{"id":"shared-id","slug":"shared","rawSlug":"shared","type":"SHARED","internalNumericId":"2"}}}`)
			default:
				io.WriteString(w, `{"data":{"organization":null}}`)
			}
		} else {
			t.Errorf("unexpected query: %s", request.Query)
		}
	}))
	defer api.Close()
	fly.SetBaseURL(api.URL)
	defer fly.SetBaseURL("")

	peer := func(account string) *wg.WireGuardState {
		pub, priv := wireguard.C25519pair()
		gateway, _ := wireguard.C25519pair()
		return &wg.WireGuardState{Org: "personal-" + account, Name: account, LocalPublic: pub, LocalPrivate: priv,
			Peer: fly.CreatedWireGuardPeer{Pubkey: gateway, Peerip: "fdaa:0:1::2", Endpointip: "127.0.0.1"}}
	}
	a, b := peer("a"), peer("b")
	shared := peer("shared")
	shared.Org = "shared"
	// Include the ambiguous pre-upgrade entry as well as canonical entries.
	viper.Set(flyctl.ConfigWireGuardState, wg.States{"personal": a, "personal-a": a, "personal-b": b, "shared": shared})
	establish := func(account, slug string) *agent.EstablishResponse {
		t.Helper()
		reply := personalCommand(t, ctx, srv, "fo1_"+account, "establish", slug, "")
		require.True(t, strings.HasPrefix(reply, "ok "), reply)
		var response agent.EstablishResponse
		require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(reply, "ok ")), &response))

		return &response
	}
	const parent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	// Ensure a fresh UDP tunnel measures the saved peer, endpoint and
	// device startup without claiming a WebSocket connection.
	var fresh struct{ Trace *wg.TunnelTrace }
	reply := personalCommand(t, ctx, srv, "fo1_a", "establish-trace", "personal", "", parent)
	require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(reply, "ok ")), &fresh))
	require.NotNil(t, fresh.Trace)
	require.False(t, fresh.Trace.Reused)
	require.NotZero(t, fresh.Trace.PeerSetup.Start)
	require.NotZero(t, fresh.Trace.EndpointLookup.Start)
	require.NotZero(t, fresh.Trace.DeviceUp.Start)
	require.False(t, fresh.Trace.DeviceUp.Failed)
	require.Zero(t, fresh.Trace.Upgrade)

	require.Equal(t, "a", establish("a", "personal").WireGuardState.Name)
	require.Equal(t, "b", establish("b", "personal").WireGuardState.Name)
	require.Equal(t, "a", establish("a", "personal-a").WireGuardState.Name)
	require.Equal(t, "b", establish("b", "personal-b").WireGuardState.Name)
	sharedA := establish("a", "shared")
	sharedB := establish("b", "shared")
	require.Equal(t, sharedA, sharedB)

	// Ensure a new traced command can join a tunnel created by a prior
	// untraced invocation without disclosing that account's key in telemetry.
	reply = personalCommand(t, ctx, srv, "fo1_b", "establish-trace", "shared", "", parent)
	var traced struct {
		agent.EstablishResponse
		Trace *wg.TunnelTrace
	}
	require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(reply, "ok ")), &traced))
	require.Equal(t, *sharedA, traced.EstablishResponse)
	require.NotNil(t, traced.Trace)
	require.True(t, traced.Trace.Reused)
	require.NotZero(t, traced.Trace.TunnelID)
	require.NotZero(t, traced.Trace.PeerID)
	require.False(t, traced.Trace.Setup.Start.IsZero())
	require.Zero(t, traced.Trace.PeerSetup)
	require.Zero(t, traced.Trace.DeviceUp)

	// Ensure reuse still resolves the organization before checking the cache.
	lookup := traced.Trace.OrganizationLookup
	require.NotNil(t, lookup)
	require.False(t, lookup.Failed)
	require.False(t, lookup.Start.IsZero())
	// A local GraphQL response can finish within one Windows clock tick.
	require.False(t, lookup.Start.After(traced.Trace.Setup.Start))
	require.True(t, lookup.GotConn)
	require.True(t, lookup.WroteRequest)
	require.True(t, lookup.FirstByte)

	// Ensure a null GraphQL result returns the lookup without entering setup.
	reply = personalCommand(t, ctx, srv, "fo1_b", "establish-trace", "missing", "", parent)
	var failure agent.ErrorDiagnosticsResponse
	require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(reply, "err ")), &failure))
	require.Equal(t, "organization_lookup", failure.Operation)
	require.NotNil(t, failure.Trace)
	require.NotNil(t, failure.Trace.OrganizationLookup)
	require.True(t, failure.Trace.OrganizationLookup.Failed)
	require.True(t, failure.Trace.OrganizationLookup.FirstByte)
	require.Zero(t, failure.Trace.Setup)

	// Control requests still using the alias resolve it with their own tokens.
	for _, account := range []string{"a", "b"} {
		session := &session{srv: srv, tokens: tokens.Parse("fo1_" + account)}
		tunnel, err := session.tunnelFor(ctx, "personal", "")
		require.NoError(t, err)
		require.Equal(t, account, tunnel.State.Name)
	}

	// A transport request carries no credentials, so the alias must not be
	// resolved for it: the agent's own account (a) is not necessarily the caller.
	require.Equal(t, "err This command cannot use the updated agent with the personal organization alias. Update flyctl and restart this command.", personalCommand(t, ctx, srv, "", "connect", "personal", "[fdaa:0:1::9]:80", "200", ""))
	require.Equal(t, "err tunnel unavailable", personalCommand(t, ctx, srv, "", "ping6", "personal"))
	require.Equal(t, "err tunnel unavailable", personalCommand(t, ctx, srv, "", "connect", "personal-missing", "[fdaa:0:1::9]:80", "200", ""))
}

func newPersonalServer(t *testing.T) (context.Context, *server) {
	t.Helper()
	for _, key := range []string{"CI", "GITHUB_ACTIONS", "CONTINUOUS_INTEGRATION", "BUILD_NUMBER", "RUN_ID"} {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}
	t.Setenv("WSWG", "")
	t.Setenv("FLY_AGENT_WG_REGION", "")
	viper.Reset()
	t.Cleanup(viper.Reset)
	t.Chdir(t.TempDir())
	ctx := state.WithConfigDirectory(config.NewContext(t.Context(), &config.Config{}), t.TempDir())
	path := state.ConfigFile(ctx)
	require.NoError(t, os.WriteFile(path, nil, 0600))
	at, err := latestChange(path)
	require.NoError(t, err)

	srv := &server{Options: Options{ConfigFile: path, Logger: log.New(io.Discard, "", 0)},
		runCtx: ctx, currentChange: at, tokens: tokens.Parse("fo1_a"),
		tunnels: make(map[tunnelKey]*wg.Tunnel), cancelTokenMonitoring: func() {}}
	t.Cleanup(func() {
		for _, tunnel := range srv.tunnels {
			assert.NoError(t, tunnel.Close())
		}
	})

	return ctx, srv
}

func personalCommand(t *testing.T, ctx context.Context, srv *server, token, verb string, args ...string) string {
	t.Helper()
	client, conn := net.Pipe()
	require.NoError(t, client.SetDeadline(time.Now().Add(5*time.Second)))
	done := make(chan struct{})
	go func() { defer close(done); runSession(ctx, srv, conn, 1) }()
	defer func() { client.Close(); <-done }()
	if token != "" {
		require.NoError(t, proto.Write(client, "set-token", "str", token))
		reply, err := proto.Read(client)
		require.NoError(t, err)
		require.Equal(t, "ok", string(reply))
	}
	var frame bytes.Buffer
	require.NoError(t, proto.Write(&frame, verb, args...))
	_, err := client.Write(frame.Bytes())
	require.NoError(t, err)
	reply, err := proto.Read(client)
	require.NoError(t, err)

	return string(reply)
}
