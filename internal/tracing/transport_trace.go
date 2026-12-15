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

	start := time.Now()
	if deadline, ok := req.Context().Deadline(); ok {
		span.SetAttributes(attribute.Float64("http.client.deadline_remaining_ms", max(0, deadline.Sub(start).Seconds()*1000)))
	}

	recordPeer := func(ip netip.Addr) {
		if !ip.IsValid() {
			return
		}
		ip = ip.Unmap()
		family := "ipv6"
		if ip.Is4() {
			family = "ipv4"
		}
		span.SetAttributes(attribute.String("http.client.ip_family", family),
			attribute.String("http.client.address_class", addressClass(ip)))
	}
	recordDial := func(addr string) {
		if peer, err := netip.ParseAddrPort(addr); err == nil {
			recordPeer(peer.Addr())
		}
	}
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
		GetConn: func(string) {
			mu.Lock()
			defer mu.Unlock()
			// net/http can retry on the same trace after a stale pooled
			// connection. Ignore outstanding dials from the previous try.
			clear(dials)
			if connected {
				connected = false
				span.SetAttributes(attribute.Bool("http.client.connection_reused", false),
					attribute.Float64("http.client.connection_idle_ms", 0))
			}
		},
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
			if !connected {
				dials[network+" "+addr] = time.Now()
				// A request deadline can end the span before ConnectDone.
				recordDial(addr)
			}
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
				if connected || len(dials) == 0 {
					recordDial(addr)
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
			mu.Lock()
			defer mu.Unlock()
			// The chosen connection (possibly pooled) wins over a late dial.
			connected = true
			span.SetAttributes(attribute.Bool("http.client.connection_reused", info.Reused),
				attribute.Float64("http.client.connection_idle_ms", info.IdleTime.Seconds()*1000))
			if addr, ok := info.Conn.RemoteAddr().(*net.TCPAddr); ok {
				recordPeer(addr.AddrPort().Addr())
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

var benchmarkNetwork = netip.MustParsePrefix("198.18.0.0/15")

// Classify the socket peer, which may be an intermediary. Benchmark addresses
// can be synthesized by a local resolver but do not prove proxy use.
func addressClass(ip netip.Addr) string {
	switch {
	case benchmarkNetwork.Contains(ip):
		return "benchmark"
	case ip.IsLoopback():
		return "loopback"
	case ip.IsPrivate():
		return "private"
	case ip.IsLinkLocalUnicast():
		return "link_local"
	case ip.IsGlobalUnicast():
		return "global_unicast"
	default:
		return "other"
	}
}
