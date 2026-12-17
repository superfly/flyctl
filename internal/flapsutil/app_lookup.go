package flapsutil

import (
	"context"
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
)

type appLookupKey struct{}

// Only the synchronous GetApp call owns this state. Count below both fly-go
// retry layers to exclude mixed failures and EOFs from decoding a response.
type appLookup struct {
	attempts, eofs int
	recovery       bool
	conn           *http.ClientConn
}

const flapsAppAttempts = 3 // fly-go's initial GET and two retries

// GetInitialApp gives deploy and SSH console one fresh connection after
// exhausting the normal GET budget entirely on pre-response EOFs.
func GetInitialApp(ctx context.Context, name string) (*flaps.App, error) {
	client := ClientFromContext(ctx)
	lookup := new(appLookup)
	ctx = context.WithValue(ctx, appLookupKey{}, lookup)
	app, err := client.GetApp(ctx, name)
	if !errors.Is(err, io.EOF) || lookup.attempts != flapsAppAttempts || lookup.eofs != flapsAppAttempts {
		return app, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	lookup.recovery = true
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
	if lookup.eofs == flapsAppAttempts+1 && errors.Is(err, io.EOF) {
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
	l, ok := req.Context().Value(appLookupKey{}).(*appLookup)
	if !ok {
		return t.base.RoundTrip(req)
	}
	l.attempts++
	base := t.base
	transport, standard := base.(*http.Transport)
	if l.recovery {
		// Do not follow redirects beyond the shared budget.
		if l.attempts > flapsAppAttempts+1 {
			return nil, errors.New("app lookup retry limit reached")
		}
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		if standard {
			// A single ClientConn bypasses the pool and net/http's own retries.
			conn, err := freshAppConnection(transport, req)
			if err != nil {
				return nil, finalLookupError{err}
			}
			l.conn = conn
			base = conn
		}
	}
	var conns atomic.Int32
	var started atomic.Bool
	trace := &httptrace.ClientTrace{
		GotConn:              func(httptrace.GotConnInfo) { conns.Add(1) },
		GotFirstResponseByte: func() { started.Store(true) },
	}
	resp, err := base.RoundTrip(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	// ClientConn exposes the read error normally unwrapped by Transport.
	plainEOF := err == io.EOF || (l.conn != nil && errors.Is(err, io.EOF))
	// A pooled transport may silently resend a GET on a different connection.
	singleAttempt := !standard || l.conn != nil || conns.Load() == 1
	if plainEOF && resp == nil && !started.Load() && singleAttempt && req.Method == http.MethodGet && req.Body == nil {
		l.eofs++
	}
	if l.recovery {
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
