package flapsutil

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sync/atomic"
	"time"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/tracing"
	"go.opentelemetry.io/otel/attribute"
)

type appLookupKey struct{}

// Only the synchronous GetApp call owns this state. Count below both fly-go
// retry layers to exclude mixed failures and EOFs from decoding a response.
type appLookup struct {
	attempts int
	eofs     int
	excluded string
	phase    string

	recoveryAttempt int
	conn            *http.ClientConn
}

const maxFlapsAppAttempts = 3 // fly-go's initial GET and up to two retries

// GetInitialApp gives deploy and SSH console one fresh connection after
// exhausting the normal GET budget entirely on pre-response EOFs.
func GetInitialApp(ctx context.Context, name string) (result *flaps.App, retErr error) {
	client := ClientFromContext(ctx)
	lookup := &appLookup{phase: "request"}
	ctx, details := tracing.StartLookup(ctx)
	decision := "not_eof"
	defer func() {
		details.Finish(ctx, "initial_app", decision, lookup.phase, retErr,
			attribute.Int("lookup.eligible_eofs", lookup.eofs),
			attribute.Bool("lookup.fresh_connection", lookup.conn != nil))
	}()
	ctx = context.WithValue(ctx, appLookupKey{}, lookup)
	app, err := client.GetApp(ctx, name)
	switch {
	case !errors.Is(err, io.EOF):
		return app, err
	// Slow requests can exhaust fly-go's elapsed budget before the third GET.
	case lookup.attempts == 0 || lookup.attempts > maxFlapsAppAttempts:
		decision = "attempt_count"
		return app, err
	case lookup.eofs != lookup.attempts:
		decision = lookup.excluded
		return app, err
	}
	if err := ctx.Err(); err != nil {
		decision = "context_done"
		return nil, err
	}

	decision = "attempted"
	lookup.recoveryAttempt = lookup.attempts + 1
	ctx, cancel := context.WithTimeout(fly.WithoutHTTPRetries(ctx), 5*time.Second)
	defer cancel()
	app, err = client.GetApp(ctx, name)
	if lookup.conn != nil {
		lookup.conn.Close()
	}
	if final, ok := errors.AsType[finalLookupError](err); ok {
		if u, ok := err.(*url.Error); ok {
			restored := *u
			restored.Err = final.error
			err = &restored
		} else {
			err = fmt.Errorf("reading app %q: %w", name, final.error)
		}
	}
	if lookup.eofs == lookup.recoveryAttempt && errors.Is(err, io.EOF) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		err = fmt.Errorf("looking up app %q: connection closed before a response: %w", name, err)
		err = flyerr.WithSuggestion(err, "Retry the command. No deployment or SSH command was started.")
	}

	return app, err
}

type appLookupTransport struct{ base http.RoundTripper }

// WithoutHTTPRetries covers rehttp, but Flaps also retries send errors and
// HTTP/2 peer resets while reading a body.
// Keep the final cause opaque to Flaps and restore it on return to the caller.
type finalLookupError struct{ error }

type finalLookupBody struct{ io.ReadCloser }

func (b finalLookupBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		return n, finalLookupError{err}
	}

	return n, err
}

func (t appLookupTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet && req.Context().Value(freshReadKey{}) == true {
		if transport, ok := t.base.(*http.Transport); ok {
			fresh := transport.Clone()
			fresh.DisableKeepAlives = true
			return fresh.RoundTrip(req)
		}
	}
	l, ok := req.Context().Value(appLookupKey{}).(*appLookup)
	if !ok {
		return t.base.RoundTrip(req)
	}
	l.attempts++
	l.phase = "request"
	base := t.base
	transport, standard := base.(*http.Transport)
	if l.recoveryAttempt != 0 {
		// Never follow a redirect on the single recovery GET.
		if l.attempts > l.recoveryAttempt {
			return nil, errors.New("app lookup retry limit reached")
		}
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		if standard {
			// A single ClientConn bypasses the pool and net/http's own retries.
			l.phase = "connect"
			conn, err := freshAppConnection(transport, req)
			if err != nil {
				return nil, finalLookupError{err}
			}
			l.conn = conn
			base = conn
		}
	}
	var requested, acquired atomic.Int32
	var started atomic.Bool
	var handshakeEOF atomic.Bool
	trace := &httptrace.ClientTrace{
		GotConn:              func(httptrace.GotConnInfo) { acquired.Add(1) },
		GotFirstResponseByte: func() { started.Store(true) },
		GetConn:              func(string) { requested.Add(1) },
		TLSHandshakeDone:     func(_ tls.ConnectionState, err error) { handshakeEOF.Store(errors.Is(err, io.EOF)) },
	}
	resp, err := base.RoundTrip(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	// ClientConn exposes the read error normally unwrapped by Transport.
	plainEOF := err == io.EOF || (l.conn != nil && errors.Is(err, io.EOF))
	// A pooled transport may silently resend a GET on a different connection.
	// A TLS EOF can precede GotConn. Count GetConn calls because one HTTPS
	// proxy connection can involve both proxy and origin TLS handshakes.
	conns := acquired.Load()
	singleAttempt := !standard || l.conn != nil || conns == 1 ||
		(conns == 0 && requested.Load() == 1 && handshakeEOF.Load())
	l.phase = "before_headers"
	if resp != nil {
		l.phase = "response"
	} else if started.Load() {
		l.phase = "partial_headers"
	}
	switch {
	case resp != nil:
		l.excluded = "response_received"
	case !plainEOF:
		l.excluded = "other_error"
	case started.Load():
		l.excluded = "partial_headers"
	case !singleAttempt:
		l.excluded = "connection_count"
	case req.Method != http.MethodGet || req.Body != nil:
		l.excluded = "request_shape"
	default:
		l.eofs++
	}
	if l.recoveryAttempt != 0 {
		if err != nil {
			return nil, finalLookupError{err}
		}
		if resp.Body != nil {
			resp.Body = finalLookupBody{resp.Body}
		}
	}

	return resp, err
}

// NewClientConn consults Proxy with a synthetic request that omits the
// port and path. Preserve the original request's proxy selection.
func freshAppConnection(transport *http.Transport, req *http.Request) (*http.ClientConn, error) {
	if transport.Proxy != nil {
		proxy, err := transport.Proxy(req)
		if err != nil {
			return nil, err
		}
		transport = transport.Clone()
		transport.Proxy = http.ProxyURL(proxy)
	}
	address := net.JoinHostPort(req.URL.Hostname(), req.URL.Port())

	return transport.NewClientConn(req.Context(), req.URL.Scheme, address)
}
