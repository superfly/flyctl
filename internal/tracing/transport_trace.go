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
	dials     map[string]transportDial
	connected bool
	handshake time.Time
	tlsOK     bool

	connect, tls, conn, request, firstByte []attribute.KeyValue
}

type transportDial struct {
	start time.Time
	ip    netip.Addr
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
	if deadline, ok := req.Context().Deadline(); ok {
		span.SetAttributes(attribute.Float64("http.client.deadline_remaining_ms", max(0, deadline.Sub(attempt.start).Seconds()*1000)))
	}
	finish := func() {
		mu.Lock()
		defer mu.Unlock()
		attrs := []attribute.KeyValue{attribute.Int("http.client.get_conn_count", count)}
		if !ambiguousDial {
			// net/http can return before detached dials finish. Report the
			// latest outstanding target without claiming a connection result.
			if !attempt.connected && len(attempt.dials) > 0 {
				var pending transportDial
				for _, dial := range attempt.dials {
					if dial.start.After(pending.start) {
						pending = dial
					}
				}
				attrs = appendPeer(attrs, pending.ip)
			} else {
				attrs = append(attrs, attempt.connect...)
			}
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
			if count > 0 && attempt.conn == nil {
				// Overlapping acquisitions have no callback IDs.
				ambiguousDial = true
			}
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
				attempt.dials = make(map[string]transportDial)
			}
			peer, _ := netip.ParseAddrPort(addr)
			attempt.dials[network+" "+addr] = transportDial{start: time.Now(), ip: peer.Addr()}
		},
		ConnectDone: func(network, addr string, err error) {
			mu.Lock()
			defer mu.Unlock()
			key := network + " " + addr
			dial, ok := attempt.dials[key]
			delete(attempt.dials, key)
			if !ok || attempt.conn != nil || attempt.connected {
				return
			}
			attempt.connected = err == nil
			attempt.connect = []attribute.KeyValue{
				elapsedMS("http.client.connect_ms", dial.start),
				attribute.Bool("http.client.connect_ok", err == nil),
			}
			// Failed dials and TLS handshakes never reach GotConn.
			attempt.connect = appendPeer(attempt.connect, dial.ip)
		},
		TLSHandshakeStart: func() {
			mu.Lock()
			defer mu.Unlock()
			if attempt.conn == nil {
				attempt.handshake = time.Now()
			}
		},
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			mu.Lock()
			defer mu.Unlock()
			if attempt.conn != nil || attempt.handshake.IsZero() {
				return
			}
			attempt.tlsOK = err == nil
			attempt.tls = []attribute.KeyValue{
				elapsedMS("http.client.tls_ms", attempt.handshake),
				attribute.Bool("http.client.tls_ok", attempt.tlsOK),
			}
			attempt.handshake = time.Time{}
		},
		GotConn: func(info httptrace.GotConnInfo) {
			mu.Lock()
			defer mu.Unlock()
			conn, isTLS := info.Conn.(*tls.Conn)
			var state tls.ConnectionState
			if isTLS {
				state = conn.ConnectionState()
			}
			if info.Reused {
				// An HTTP/1 handoff can win before the competing dial even
				// leaves DNS. HTTP/2's WasIdle describes active streams, not
				// how the connection was acquired. Neither rules out a dial
				// whose callbacks can arrive during a subsequent retry.
				sawDial := len(attempt.dials) > 0 || !attempt.handshake.IsZero() || attempt.connect != nil
				if !info.WasIdle || state.NegotiatedProtocol == "h2" || sawDial {
					ambiguousDial = true
				}
				attempt.connect, attempt.tls = nil, nil
			} else if isTLS && !attempt.tlsOK {
				// A waiter can be the first user of another request's
				// HTTP/2 connection, even though Reused is false.
				ambiguousDial = true
			}
			attempt.dials = nil
			attempt.conn = []attribute.KeyValue{
				attribute.Bool("http.client.connection_reused", info.Reused),
				attribute.Float64("http.client.connection_idle_ms", info.IdleTime.Seconds()*1000),
			}
			if addr, ok := info.Conn.RemoteAddr().(*net.TCPAddr); ok {
				attempt.conn = appendPeer(attempt.conn, addr.AddrPort().Addr())
			}
			if isTLS {
				attempt.conn = append(attempt.conn, alpn(state))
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

func appendPeer(attrs []attribute.KeyValue, ip netip.Addr) []attribute.KeyValue {
	if !ip.IsValid() {
		return attrs
	}
	ip = ip.Unmap()
	family := "ipv6"
	if ip.Is4() {
		family = "ipv4"
	}

	return append(attrs, attribute.String("http.client.ip_family", family),
		attribute.String("http.client.address_class", addressClass(ip)))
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
