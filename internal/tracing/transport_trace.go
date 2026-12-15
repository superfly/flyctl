package tracing

import (
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// A single RoundTrip can retry a request on another connection. Keep the
// attributes local until it returns so only the final attempt reaches the span.
type transportAttempt struct {
	start     time.Time
	dials     map[string]time.Time
	connected bool
	handshake time.Time

	connect, tls, conn, request, firstByte []attribute.KeyValue
}

func transportTrace(req *http.Request, span trace.Span) (*httptrace.ClientTrace, func()) {
	// A custom transport can override the environment's proxy selection.
	if proxy, err := http.ProxyFromEnvironment(req); err == nil {
		span.SetAttributes(attribute.Bool("http.client.proxy_from_env", proxy != nil))
	}

	var mu sync.Mutex
	var count int
	var ambiguousDial bool
	attempt := transportAttempt{start: time.Now()}
	finish := func() {
		mu.Lock()
		defer mu.Unlock()
		attrs := []attribute.KeyValue{attribute.Int("http.client.get_conn_count", count)}
		if !ambiguousDial {
			attrs = append(attrs, attempt.connect...)
			attrs = append(attrs, attempt.tls...)
		}
		attrs = append(attrs, attempt.conn...)
		attrs = append(attrs, attempt.request...)
		attrs = append(attrs, attempt.firstByte...)
		span.SetAttributes(attrs...)
	}

	hooks := &httptrace.ClientTrace{
		GetConn: func(string) {
			mu.Lock()
			defer mu.Unlock()
			count++
			attempt = transportAttempt{start: time.Now()}
		},
		ConnectStart: func(network, addr string) {
			mu.Lock()
			defer mu.Unlock()
			if attempt.conn != nil || attempt.connected {
				return
			}
			// Pair racing dials locally without exporting addresses.
			if attempt.dials == nil {
				attempt.dials = make(map[string]time.Time)
			}
			attempt.dials[network+" "+addr] = time.Now()
		},
		ConnectDone: func(network, addr string, err error) {
			mu.Lock()
			defer mu.Unlock()
			key := network + " " + addr
			since, ok := attempt.dials[key]
			delete(attempt.dials, key)
			if !ok || attempt.conn != nil || attempt.connected {
				return
			}
			attempt.connected = err == nil
			attempt.connect = []attribute.KeyValue{
				elapsedMS("http.client.connect_ms", since),
				attribute.Bool("http.client.connect_ok", err == nil),
			}
			// GotConn never runs if the TLS handshake fails.
			if peer, parseErr := netip.ParseAddrPort(addr); err == nil && parseErr == nil {
				attempt.connect = append(attempt.connect, ipFamily(peer.Addr()))
			}
		},
		TLSHandshakeStart: func() {
			mu.Lock()
			defer mu.Unlock()
			if attempt.conn == nil {
				attempt.handshake = time.Now()
			}
		},
		TLSHandshakeDone: func(state tls.ConnectionState, err error) {
			mu.Lock()
			defer mu.Unlock()
			if attempt.conn != nil || attempt.handshake.IsZero() {
				return
			}
			attempt.tls = []attribute.KeyValue{
				elapsedMS("http.client.tls_ms", attempt.handshake),
				attribute.Bool("http.client.tls_ok", err == nil),
			}
			attempt.handshake = time.Time{}
			if err == nil {
				attempt.tls = append(attempt.tls, alpn(state))
			}
		},
		GotConn: func(info httptrace.GotConnInfo) {
			mu.Lock()
			defer mu.Unlock()
			// A pooled connection can win while our own dial continues in
			// the background. Drop its earlier observations and ignore late ones.
			if info.Reused {
				// Hooks carry no dial ID. If this dial is still running we
				// cannot attribute its callbacks during a subsequent retry.
				if len(attempt.dials) > 0 || !attempt.handshake.IsZero() || attempt.connected {
					ambiguousDial = true
				}
				attempt.connect, attempt.tls = nil, nil
			}
			attempt.dials = nil
			attempt.conn = []attribute.KeyValue{
				attribute.Bool("http.client.connection_reused", info.Reused),
				attribute.Float64("http.client.connection_idle_ms", info.IdleTime.Seconds()*1000),
			}
			if addr, ok := info.Conn.RemoteAddr().(*net.TCPAddr); ok {
				attempt.conn = append(attempt.conn, ipFamily(addr.AddrPort().Addr()))
			}
			if conn, ok := info.Conn.(*tls.Conn); ok && (info.Reused || ambiguousDial || attempt.tls == nil) {
				attempt.conn = append(attempt.conn, alpn(conn.ConnectionState()))
			}
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			mu.Lock()
			defer mu.Unlock()
			// For HTTP/1 this can precede the final buffer flush. Successful
			// serialization says nothing about delivery to the socket.
			if attempt.conn != nil {
				attempt.request = []attribute.KeyValue{
					elapsedMS("http.client.serialization_ms", attempt.start),
					attribute.Bool("http.client.request_serialized", info.Err == nil),
				}
			}
		},
		GotFirstResponseByte: func() {
			mu.Lock()
			defer mu.Unlock()
			if attempt.conn != nil {
				attempt.firstByte = []attribute.KeyValue{elapsedMS("http.client.first_response_byte_ms", attempt.start)}
			}
		},
	}

	return hooks, finish
}

func elapsedMS(key string, since time.Time) attribute.KeyValue {
	return attribute.Float64(key, time.Since(since).Seconds()*1000)
}

func ipFamily(ip netip.Addr) attribute.KeyValue {
	family := "ipv6"
	if ip.Unmap().Is4() {
		family = "ipv4"
	}

	return attribute.String("http.client.ip_family", family)
}

func alpn(state tls.ConnectionState) attribute.KeyValue {
	protocol := state.NegotiatedProtocol
	switch protocol {
	case "":
		protocol = "none"
	case "h2", "http/1.1":
	default:
		protocol = "other"
	}

	return attribute.String("http.client.alpn", protocol)
}
