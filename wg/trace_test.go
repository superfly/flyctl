package wg

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

const testTraceparent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"

// Ensure only an explicitly traced probe sends EDNS0 metadata, even if
// ordinary lookups share its context, name, resolver and tunnel.
func TestTraceProbeDNS(t *testing.T) {
	tunnel := localProbeTunnel(t)
	listener, err := tunnel.net.ListenTCP(&net.TCPAddr{IP: tunnel.dnsIP, Port: 53})
	require.NoError(t, err)
	defer listener.Close()
	queries := make(chan *dns.Msg, 3)
	go func() {
		for range 3 {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			d := dns.Conn{Conn: c}
			if q, err := d.ReadMsg(); err == nil {
				queries <- q
				_ = d.WriteMsg(new(dns.Msg).SetReply(q))
			}
			_ = c.Close()
		}
	}()

	ctx, tr := WithTunnelTrace(t.Context(), testTraceparent)
	tunnel.RecordTunnelTrace(ctx, false)
	require.NotZero(t, tr.TunnelID)
	pub, err := base64.StdEncoding.DecodeString(tunnel.State.LocalPublic)
	require.NoError(t, err)
	hash := sha256.Sum256(pub)
	require.Equal(t, hash[:16], tr.PeerID[:])

	ctx, attempt := WithTunnelTrace(t.Context(), testTraceparent)
	_, err = tunnel.Probe(ctx)
	require.NoError(t, err)
	require.Equal(t, tr.TunnelID, attempt.TunnelID)
	require.NotZero(t, attempt.DNSDial.Start)
	require.False(t, attempt.DNSExchange.Start.Before(attempt.DNSDial.Start))
	query := <-queries
	require.Equal(t, dns.TypeAAAA, query.Question[0].Qtype)
	require.Equal(t, "_api.internal.", query.Question[0].Name)
	require.NotNil(t, query.IsEdns0())
	require.Equal(t, []dns.EDNS0{&dns.EDNS0_LOCAL{Code: 65001, Data: []byte(testTraceparent)}}, query.IsEdns0().Option)

	_, err = tunnel.LookupAAAA(ctx, "_api.internal")
	require.NoError(t, err)
	require.Nil(t, (<-queries).IsEdns0())
	_, err = tunnel.Probe(t.Context())
	require.NoError(t, err)
	require.Nil(t, (<-queries).IsEdns0())
}

// Ensure a rejected upgrade still records timing, and neither unsampled nor
// malformed parents can be forwarded to the gateway.
func TestTraceGatewayUpgrade(t *testing.T) {
	received := make(chan string, 1)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Header.Get("traceparent")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	for _, parent := range []string{testTraceparent, testTraceparent[:54] + "0", "00-invalid-01"} {
		for _, authorization := range []string{"", "token"} {
			ctx, tr := WithTunnelTrace(t.Context(), parent)
			_, err := dialGatewayWebsocket(ctx, t.Context(), strings.TrimPrefix(srv.URL, "https://"), "", false, authorization)
			require.Error(t, err)
			if parent == testTraceparent {
				require.Equal(t, parent, <-received)
				require.True(t, tr.Upgrade.Failed)
				require.Greater(t, tr.Upgrade.Duration, time.Duration(0))
			} else {
				require.Empty(t, <-received)
				require.Nil(t, tr)
			}
		}
	}
}

// Ensure wrapped resolver errors retain independent flags without sending endpoint details over agent IPC.
func TestEndpointLookupFailure(t *testing.T) {
	dns := &net.DNSError{Name: "private.test", Server: "private-resolver", Err: "private error", IsTimeout: true, IsTemporary: true}
	tr := &TunnelTrace{EndpointFailure: endpointLookupFailure(fmt.Errorf("wrapped: %w", dns), true)}
	data, err := json.Marshal(tr)
	require.NoError(t, err)
	require.NotContains(t, string(data), "private")
	var decoded TunnelTrace
	require.NoError(t, json.Unmarshal(data, &decoded))
	require.Equal(t, &EndpointLookupFailure{WebSocket: true, DNS: true, Timeout: true, Temporary: true}, decoded.EndpointFailure)
	require.Equal(t, &EndpointLookupFailure{DNS: true, NotFound: true}, endpointLookupFailure(&net.DNSError{IsNotFound: true}, false))
	require.Equal(t, &EndpointLookupFailure{}, endpointLookupFailure(fmt.Errorf("no such host"), false))
}
