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

// transportTrace annotates the existing HTTP span. The proxy flag describes
// environment selection only, since a custom transport can override it.
func transportTrace(req *http.Request, span trace.Span) *httptrace.ClientTrace {
	if proxy, err := http.ProxyFromEnvironment(req); err == nil {
		span.SetAttributes(attribute.Bool("http.client.proxy_from_env", proxy != nil))
	}

	recordFamily := func(ip netip.Addr) {
		family := "ipv6"
		if ip.Unmap().Is4() {
			family = "ipv4"
		}
		span.SetAttributes(attribute.String("http.client.ip_family", family))
	}
	start := time.Now()
	elapsed := func(key string, since time.Time) attribute.KeyValue {
		return attribute.Float64(key, time.Since(since).Seconds()*1000)
	}

	// Hooks can overlap, particularly when IPv4 and IPv6 race. Pair dials
	// locally without exporting any hostnames, addresses or raw errors.
	var mu sync.Mutex
	var dns, handshake time.Time
	dials := make(map[string]time.Time)
	var connected bool

	return &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) {
			mu.Lock()
			defer mu.Unlock()
			dns = time.Now()
		},
		DNSDone: func(info httptrace.DNSDoneInfo) {
			mu.Lock()
			defer mu.Unlock()
			if !dns.IsZero() {
				span.SetAttributes(elapsed("http.client.dns_ms", dns), attribute.Bool("http.client.dns_ok", info.Err == nil))
			}
		},
		ConnectStart: func(network, addr string) {
			mu.Lock()
			defer mu.Unlock()
			dials[network+" "+addr] = time.Now()
		},
		ConnectDone: func(network, addr string, err error) {
			mu.Lock()
			defer mu.Unlock()
			key := network + " " + addr
			since, ok := dials[key]
			delete(dials, key)
			// A losing dial can finish after the winning TCP connection.
			if ok && !connected {
				connected = err == nil
				span.SetAttributes(elapsed("http.client.connect_ms", since), attribute.Bool("http.client.connect_ok", connected))
				// GotConn never runs if the TLS handshake fails.
				if peer, err := netip.ParseAddrPort(addr); connected && err == nil {
					recordFamily(peer.Addr())
				}
			}
		},
		TLSHandshakeStart: func() {
			mu.Lock()
			defer mu.Unlock()
			handshake = time.Now()
		},
		TLSHandshakeDone: func(state tls.ConnectionState, err error) {
			mu.Lock()
			defer mu.Unlock()
			if !handshake.IsZero() {
				span.SetAttributes(elapsed("http.client.tls_ms", handshake), attribute.Bool("http.client.tls_ok", err == nil))
			}
			if err == nil {
				span.SetAttributes(alpn(state))
			}
		},
		GotConn: func(info httptrace.GotConnInfo) {
			span.SetAttributes(attribute.Bool("http.client.connection_reused", info.Reused),
				attribute.Float64("http.client.connection_idle_ms", info.IdleTime.Seconds()*1000))
			if addr, ok := info.Conn.RemoteAddr().(*net.TCPAddr); ok {
				recordFamily(addr.AddrPort().Addr())
			}
			if conn, ok := info.Conn.(*tls.Conn); ok && info.Reused {
				span.SetAttributes(alpn(conn.ConnectionState()))
			}
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			span.SetAttributes(elapsed("http.client.write_ms", start), attribute.Bool("http.client.write_ok", info.Err == nil))
		},
		GotFirstResponseByte: func() {
			span.SetAttributes(elapsed("http.client.first_response_byte_ms", start))
		},
	}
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
