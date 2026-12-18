package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/superfly/flyctl/agent/internal/proto"
	"github.com/superfly/flyctl/wg"
)

// Ensure a failed probe and its successful retry get separate traceparents,
// with the agent's timings under the right attempt and no raw errors.
func TestTracedProbeRetry(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx, root := provider.Tracer("test").Start(ctx, "wait")
	tr := &wg.TunnelTrace{
		TunnelID: [16]byte{1}, PeerID: [16]byte{2},
		DNSDial: wg.TracePhase{Start: time.Now(), Duration: time.Millisecond, Failed: true},
	}
	failure, err := json.Marshal(ErrorDiagnosticsResponse{Message: timedOutProbe, Operation: "tunnel_probe", Reason: "deadline", Trace: tr})
	require.NoError(t, err)
	tr.DNSDial.Failed = false
	tr.DNSExchange = wg.TracePhase{Start: tr.DNSDial.Start.Add(time.Millisecond), Duration: 2 * time.Millisecond}
	success, err := json.Marshal(tr)
	require.NoError(t, err)
	client, requests := traceClient(t, `ok {"ErrorDiagnostics":true,"TunnelTracing":true}`, "err "+string(failure), "ok "+string(success))
	_, err = client.Ping(ctx)
	require.NoError(t, err)
	require.NoError(t, client.WaitForTunnel(ctx, "acme", ""))
	root.End()
	require.Equal(t, "ping", <-requests)

	spans := recorder.Ended()
	require.Len(t, spans, 6)
	for _, rpc := range []sdktrace.ReadOnlySpan{spans[1], spans[4]} {
		require.Equal(t, "wireguard.agent.probe", rpc.Name())
		require.Equal(t, root.SpanContext().SpanID(), rpc.Parent().SpanID())
		require.Equal(t, fmt.Sprintf("probe-trace acme  00-%s-%s-01", root.SpanContext().TraceID(), rpc.SpanContext().SpanID()), <-requests)
		require.NotContains(t, fmt.Sprint(rpc.Attributes(), rpc.Status(), rpc.Events()), "acme")
	}
	require.Equal(t, codes.Error, spans[0].Status().Code)
	require.Equal(t, codes.Error, spans[1].Status().Code)
	require.Equal(t, "wireguard.dns.dial", spans[0].Name())
	require.Equal(t, spans[1].SpanContext().SpanID(), spans[0].Parent().SpanID())
	require.Equal(t, "wireguard.dns.exchange", spans[3].Name())
	require.Equal(t, 2*time.Millisecond, spans[3].EndTime().Sub(spans[3].StartTime()))
	require.Equal(t, spans[4].SpanContext().SpanID(), spans[3].Parent().SpanID())
	require.Equal(t, codes.Unset, spans[4].Status().Code)
}

// Ensure a daemon downgrade preserves diagnostic replies and a structured
// failure named "unsupported command" never triggers another operation.
func TestTracedCommandDowngrade(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx, root := sdktrace.NewTracerProvider().Tracer("test").Start(ctx, "command")
	defer root.End()
	client, requests := traceClient(t, "err unsupported command", `err {"message":"unsupported command","operation":"tunnel_establish","reason":"other"}`)
	client.errorDiagnostics.Store(true)
	client.tunnelTracing.Store(true)
	_, err := client.Reestablish(ctx, "acme", "blue")
	require.IsType(t, &diagnosticError{}, err)
	require.True(t, strings.HasPrefix(<-requests, "reestablish-trace acme blue 00-"))
	require.Equal(t, "reestablish-diagnostics acme blue", <-requests)
	require.True(t, client.errorDiagnostics.Load())
	require.False(t, client.tunnelTracing.Load())
}

func traceClient(t *testing.T, replies ...string) (*Client, <-chan string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	requests := make(chan string, len(replies))
	go func() {
		defer close(requests)
		for _, reply := range replies {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			request, _ := proto.Read(conn)
			requests <- string(request)
			_ = proto.Write(conn, reply)
			_ = conn.Close()
		}
	}()
	client := newClient("tcp", listener.Addr().String())
	client.agentRefusedTokens = true

	return client, requests
}

// Ensure a peer setup error ends the trace before the gateway and never
// exports the diagnostic response's raw error or the organization slug.
func TestTracedPeerFailure(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	ctx, root := provider.Tracer("test").Start(t.Context(), "command")
	defer root.End()

	phase := wg.TracePhase{Start: time.Now(), Duration: time.Millisecond, Failed: true}
	data, err := json.Marshal(ErrorDiagnosticsResponse{
		Message: "private error", Operation: "tunnel_establish", Reason: "network",
		Trace: &wg.TunnelTrace{Setup: phase, PeerSetup: phase},
	})
	require.NoError(t, err)
	client, _ := traceClient(t, "err "+string(data))
	client.errorDiagnostics.Store(true)
	client.tunnelTracing.Store(true)
	_, err = client.Establish(ctx, "acme", "")
	require.Error(t, err)
	spans := recorder.Ended()
	require.Len(t, spans, 3)
	require.Equal(t, "wireguard.tunnel.setup", spans[0].Name())
	require.Equal(t, "wireguard.peer.setup", spans[1].Name())
	require.Equal(t, "wireguard.agent.establish", spans[2].Name())
	require.Equal(t, spans[2].SpanContext().SpanID(), spans[1].Parent().SpanID())
	for _, s := range spans {
		require.Equal(t, codes.Error, s.Status().Code)
		exported := fmt.Sprint(s.Attributes(), s.Status(), s.Events())
		require.NotContains(t, exported, "private error")
		require.NotContains(t, exported, "acme")
	}
}

// Ensure the agent's failed organization request is visible before setup,
// without forwarding the GraphQL error, organization slug or endpoint.
func TestTracedOrganizationFailure(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	ctx, root := provider.Tracer("test").Start(t.Context(), "command")
	defer root.End()
	lookup := &wg.OrganizationLookupTrace{
		TracePhase: wg.TracePhase{Start: time.Now(), Duration: 13 * time.Millisecond, Failed: true},
		GotConn:    true, WroteRequest: true,
	}
	data, err := json.Marshal(ErrorDiagnosticsResponse{
		Message: "lookup acme at secret.invalid failed", Operation: "organization_lookup", Reason: "network",
		Trace: &wg.TunnelTrace{OrganizationLookup: lookup},
	})
	require.NoError(t, err)
	client, _ := traceClient(t, "err "+string(data))
	client.errorDiagnostics.Store(true)
	client.tunnelTracing.Store(true)
	_, err = client.Establish(ctx, "acme", "")
	require.Error(t, err)

	spans := recorder.Ended()
	require.Len(t, spans, 2)
	org, rpc := spans[0], spans[1]
	require.Equal(t, "wireguard.organization.lookup", org.Name())
	require.Equal(t, "wireguard.agent.establish", rpc.Name())
	require.Equal(t, rpc.SpanContext().SpanID(), org.Parent().SpanID())
	require.Equal(t, lookup.Duration, org.EndTime().Sub(org.StartTime()))
	flags := make(map[string]bool)
	for _, attr := range org.Attributes() {
		flags[string(attr.Key)] = attr.Value.AsBool()
	}
	require.Contains(t, flags, "wireguard.organization.first_response_byte")
	require.False(t, flags["wireguard.organization.first_response_byte"])
	require.True(t, flags["wireguard.organization.wrote_request"])
	for _, s := range spans {
		require.Equal(t, codes.Error, s.Status().Code)
		exported := fmt.Sprint(s.Attributes(), s.Status(), s.Events())
		require.NotContains(t, exported, "acme")
		require.NotContains(t, exported, "secret.invalid")
	}
}

// Ensure a failed lookup reports the requested transport before upgrade, without guessing for older agents.
func TestTracedEndpointLookupFailure(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failure   *wg.EndpointLookupFailure
		transport string
	}{
		{"legacy agent", nil, ""},
		{"websocket", &wg.EndpointLookupFailure{WebSocket: true, DNS: true, NotFound: true}, "websocket"},
		{"udp", &wg.EndpointLookupFailure{}, "udp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			ctx, root := provider.Tracer("test").Start(t.Context(), "command")
			defer root.End()
			phase := wg.TracePhase{Start: time.Now(), Duration: time.Millisecond, Failed: true}
			data, err := json.Marshal(ErrorDiagnosticsResponse{
				Message: "private lookup error", Operation: "tunnel_establish", Reason: "dial",
				Trace: &wg.TunnelTrace{Setup: phase, EndpointLookup: phase, EndpointFailure: tc.failure},
			})
			require.NoError(t, err)
			client, _ := traceClient(t, "err "+string(data))
			client.errorDiagnostics.Store(true)
			client.tunnelTracing.Store(true)
			_, err = client.Establish(ctx, "private-org", "")
			require.Error(t, err)
			spans := recorder.Ended()
			require.Len(t, spans, 3)
			lookup := spans[1]
			require.Equal(t, "wireguard.endpoint.lookup", lookup.Name())
			require.Equal(t, codes.Error, lookup.Status().Code)
			require.Equal(t, spans[2].SpanContext().SpanID(), lookup.Parent().SpanID())
			attrs := map[string]string{}
			for _, a := range lookup.Attributes() {
				attrs[string(a.Key)] = a.Value.Emit()
			}
			require.NotContains(t, fmt.Sprint(attrs, lookup.Status(), lookup.Events()), "private")
			require.Equal(t, tc.transport, attrs["wireguard.endpoint.requested_transport"])
			if tc.failure == nil {
				require.Empty(t, attrs)
			} else if tc.failure.DNS {
				require.Equal(t, "true", attrs["wireguard.endpoint.dns_not_found"])
				require.Equal(t, "false", attrs["wireguard.endpoint.dns_timeout"])
			} else {
				require.Equal(t, "false", attrs["wireguard.endpoint.dns_error"])
				require.NotContains(t, attrs, "wireguard.endpoint.dns_not_found")
			}
		})
	}
}
