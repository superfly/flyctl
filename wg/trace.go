package wg

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"golang.zx2c4.com/wireguard/conn"
)

// TunnelTrace belongs to one agent request. Return only measurements to the
// CLI, which owns the exporter and credentials for this invocation.
type TunnelTrace struct {
	parent string

	TunnelID, PeerID                     [16]byte
	WebSocket, Token, Reused             bool
	HandshakeRetry                       bool
	LastHandshake                        *int64                   // Unix seconds, zero means never
	OrganizationLookup                   *OrganizationLookupTrace `json:",omitempty"`
	Setup, Upgrade, DNSDial, DNSExchange TracePhase

	PeerSetup, EndpointLookup, ProxyListen TracePhase `json:",omitzero"`
	GatewayHello, GatewayAuth, GatewayInit TracePhase `json:",omitzero"`
	DeviceStart, SocketBind                TracePhase `json:",omitzero"`
}

// OrganizationLookupTrace records successful HTTP milestones across all
// attempts. Reused connections can skip DNS, connect and TLS entirely.
type OrganizationLookupTrace struct {
	TracePhase
	DNS, TCP, TLS, GotConn, WroteRequest, FirstByte bool
}

type TracePhase struct {
	Start    time.Time
	Duration time.Duration
	Failed   bool
}

func (p *TracePhase) Finish(err error) {
	p.Duration = time.Since(p.Start)
	p.Failed = err != nil
}

type tunnelTraceKey struct{}

// WithTunnelTrace accepts only the sampled W3C v00 traceparent. Keep it
// separate from the daemon's context for unrelated requests and reconnects.
func WithTunnelTrace(ctx context.Context, parent string) (context.Context, *TunnelTrace) {
	if len(parent) != 55 || !strings.HasPrefix(parent, "00-") || !strings.HasSuffix(parent, "-01") {
		return ctx, nil
	}
	remote := propagation.TraceContext{}.Extract(context.Background(), propagation.MapCarrier{"traceparent": parent})
	if !trace.SpanContextFromContext(remote).IsSampled() {
		return ctx, nil
	}
	tr := &TunnelTrace{parent: parent}

	return context.WithValue(ctx, tunnelTraceKey{}, tr), tr
}

// TunnelTraceFromContext returns the current agent request's measurements,
// or nil for unsampled requests and background reconnects.
func TunnelTraceFromContext(ctx context.Context) *TunnelTrace {
	tr, _ := ctx.Value(tunnelTraceKey{}).(*TunnelTrace)
	return tr
}

// The netstack can signal EventUp before the explicit Device.Up call.
// Observe the first bind at the socket boundary and copy it after startup.
// The device can outlive this request, so never retain the trace here.
type tracedBind struct {
	conn.Bind
	first atomic.Pointer[TracePhase]
}

func (b *tracedBind) Open(port uint16) ([]conn.ReceiveFunc, uint16, error) {
	phase := &TracePhase{Start: time.Now()}
	fns, port, err := b.Bind.Open(port)
	phase.Finish(err)
	b.first.CompareAndSwap(nil, phase)
	return fns, port, err
}

// WireGuard writes an entire device configuration, including secret keys,
// in one call. Only read the handshake timestamp of our single peer. Never
// retain the buffer, even on parse failure.
type handshakeTime struct{ seconds *int64 }

func (h *handshakeTime) Write(data []byte) (int, error) {
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		if value, ok := bytes.CutPrefix(line, []byte("last_handshake_time_sec=")); ok {
			if sec, err := strconv.ParseInt(string(value), 10, 64); err == nil {
				h.seconds = &sec
			}
			break
		}
	}

	return len(data), nil
}
