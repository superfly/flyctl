package server

import (
	"context"
	"crypto/tls"
	"net/http/httptrace"
	"sync/atomic"
	"time"

	"github.com/superfly/flyctl/wg"
)

// Hooks can run concurrently and outlive the request. Snapshot their flags
// once, so a late dial cannot mutate the reply while the agent marshals it.
func traceOrganizationLookup(ctx context.Context, tr *wg.TunnelTrace) (context.Context, func(error)) {
	lookup := &wg.OrganizationLookupTrace{}
	lookup.Start = time.Now()
	var dns, tcp, handshake, conn, written, first atomic.Bool
	hooks := &httptrace.ClientTrace{
		DNSDone: func(info httptrace.DNSDoneInfo) {
			if info.Err == nil {
				dns.Store(true)
			}
		},
		ConnectDone: func(network, _ string, err error) {
			if err == nil && (network == "tcp" || network == "tcp4" || network == "tcp6") {
				tcp.Store(true)
			}
		},
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if err == nil {
				handshake.Store(true)
			}
		},
		GotConn: func(httptrace.GotConnInfo) { conn.Store(true) },
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				written.Store(true)
			}
		},
		GotFirstResponseByte: func() { first.Store(true) },
	}

	return httptrace.WithClientTrace(ctx, hooks), func(err error) {
		lookup.Finish(err)
		lookup.DNS, lookup.TCP, lookup.TLS = dns.Load(), tcp.Load(), handshake.Load()
		lookup.GotConn, lookup.WroteRequest, lookup.FirstByte = conn.Load(), written.Load(), first.Load()
		tr.OrganizationLookup = lookup
	}
}
