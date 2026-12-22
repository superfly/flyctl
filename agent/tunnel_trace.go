package agent

import (
	"context"
	"encoding/hex"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/superfly/flyctl/wg"
)

// The CLI owns the span across the local RPC. The long-running agent can serve
// multiple accounts and must never cache a particular command's exporter.
func startTunnelSpan(ctx context.Context, verb string) (context.Context, string) {
	tracer := trace.SpanFromContext(ctx).TracerProvider().Tracer("github.com/superfly/flyctl/agent")
	ctx, span := tracer.Start(ctx, "wireguard.agent."+verb, trace.WithSpanKind(trace.SpanKindClient))
	sc := span.SpanContext()
	if !span.IsRecording() || !sc.IsSampled() {
		return ctx, ""
	}
	// Propagate only v00 trace and span IDs and the sampled bit.
	return ctx, fmt.Sprintf("00-%s-%s-01", sc.TraceID(), sc.SpanID())
}

func finishTunnelSpan(ctx context.Context, verb string, tr *wg.TunnelTrace, err error) {
	span := trace.SpanFromContext(ctx)
	defer span.End()
	if err != nil {
		span.SetStatus(codes.Error, "agent command failed")
		if verb == "probe" {
			span.SetAttributes(attribute.String("wireguard.agent.probe.result", tunnelProbeResult(err)))
		}
	}
	if tr == nil {
		return
	}

	if tr.TunnelID != [16]byte{} {
		transport := "udp"
		if tr.WebSocket {
			transport = "websocket"
		}
		span.SetAttributes(
			attribute.String("wireguard.tunnel.id", hex.EncodeToString(tr.TunnelID[:])),
			attribute.String("wireguard.transport", transport),
			attribute.Bool("wireguard.token_mode", tr.Token),
		)
	}
	if !tr.Setup.Start.IsZero() {
		span.SetAttributes(attribute.Bool("wireguard.tunnel.reused", tr.Reused))
	}
	if tr.PeerID != [16]byte{} {
		span.SetAttributes(attribute.String("wireguard.peer.id", hex.EncodeToString(tr.PeerID[:])))
	}
	if !tr.DNSDial.Start.IsZero() {
		span.SetAttributes(attribute.Bool("wireguard.handshake.retry", tr.HandshakeRetry))
	}
	if sec := tr.LastHandshake; sec != nil {
		span.SetAttributes(attribute.Bool("wireguard.handshake.seen", *sec > 0))
		if *sec > 0 {
			span.SetAttributes(attribute.Int64("wireguard.handshake.age_seconds", max(0, time.Now().Unix()-*sec)))
		}
	}

	// Both processes run on the same machine. Reconstruct the phases on
	// their original timeline, including ones that ended in a timeout.
	tracer := span.TracerProvider().Tracer("github.com/superfly/flyctl/agent")
	phase := func(name string, p wg.TracePhase, attrs ...attribute.KeyValue) {
		if p.Start.IsZero() {
			return
		}
		_, child := tracer.Start(ctx, name, trace.WithTimestamp(p.Start), trace.WithAttributes(attrs...))
		if p.Failed {
			child.SetStatus(codes.Error, "failed")
		}
		child.End(trace.WithTimestamp(p.Start.Add(p.Duration)))
	}
	if org := tr.OrganizationLookup; org != nil {
		phase("wireguard.organization.lookup", org.TracePhase,
			attribute.Bool("wireguard.organization.dns_ok", org.DNS),
			attribute.Bool("wireguard.organization.tcp_ok", org.TCP),
			attribute.Bool("wireguard.organization.tls_ok", org.TLS),
			attribute.Bool("wireguard.organization.got_connection", org.GotConn),
			attribute.Bool("wireguard.organization.wrote_request", org.WroteRequest),
			attribute.Bool("wireguard.organization.first_response_byte", org.FirstByte),
		)
	}
	phase("wireguard.tunnel.setup", tr.Setup)
	phase("wireguard.peer.setup", tr.PeerSetup)
	var endpointAttrs []attribute.KeyValue
	if f := tr.EndpointFailure; tr.EndpointLookup.Failed && f != nil {
		transport := "udp"
		if f.WebSocket {
			transport = "websocket"
		}
		endpointAttrs = append(endpointAttrs,
			attribute.String("wireguard.endpoint.requested_transport", transport),
			attribute.Bool("wireguard.endpoint.dns_error", f.DNS),
		)
		if f.DNS {
			endpointAttrs = append(endpointAttrs,
				attribute.Bool("wireguard.endpoint.dns_not_found", f.NotFound),
				attribute.Bool("wireguard.endpoint.dns_timeout", f.Timeout),
				attribute.Bool("wireguard.endpoint.dns_temporary", f.Temporary),
			)
		}
	}
	phase("wireguard.endpoint.lookup", tr.EndpointLookup, endpointAttrs...)
	phase("wireguard.proxy.listen", tr.ProxyListen)
	phase("wireguard.websocket.upgrade", tr.Upgrade)
	phase("wireguard.gateway.hello", tr.GatewayHello)
	phase("wireguard.gateway.auth", tr.GatewayAuth)
	phase("wireguard.gateway.init", tr.GatewayInit)
	phase("wireguard.device.start", tr.DeviceStart)
	phase("wireguard.device.up", tr.DeviceUp)
	phase("wireguard.dns.dial", tr.DNSDial)
	phase("wireguard.dns.exchange", tr.DNSExchange)
}
