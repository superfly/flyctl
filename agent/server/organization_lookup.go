package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/PuerkitoBio/rehttp"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/tracing"
)

// Only establishment can repeat this read. Keep the token selection and
// deadline fixed, and don't give a gateway response another HTTP attempt.
func (s *session) establishOrg(ctx context.Context, slug string) (*fly.Organization, error) {
	// fly-go groups temporary errors with 502/503. Keep its temporary
	// retries below the GraphQL reset loop so they cannot restart it.
	ctx = fly.WithoutHTTPRetries(ctx)
	base := tracing.NewAPITransport(http.DefaultTransport)
	const maxRetries = 3
	initial := rehttp.NewTransport(base,
		rehttp.RetryAll(rehttp.RetryMaxRetries(maxRetries), rehttp.RetryTemporaryErr()),
		rehttp.ExpJitterDelay(100*time.Millisecond, time.Second))
	opts := fly.ClientOptions{Tokens: s.getTokens().Copy(), Transport: &fly.Transport{UnderlyingTransport: initial}}
	var attempts, connections atomic.Int32
	var written, first atomic.Bool
	hooks := &httptrace.ClientTrace{
		GetConn:              func(string) { attempts.Add(1) },
		GotConn:              func(httptrace.GotConnInfo) { connections.Add(1) },
		WroteRequest:         func(info httptrace.WroteRequestInfo) { written.Store(info.Err == nil) },
		GotFirstResponseByte: func() { first.Store(true) },
	}
	client := flyutil.NewClientFromOptions(ctx, opts)
	org, err := client.GetOrganizationBySlug(httptrace.WithClientTrace(ctx, hooks), slug)
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// An empty response body also decodes as EOF. Require a transport
	// EOF after writing the first request and before any response bytes.
	u, ok := errors.AsType[*url.Error](err)
	if !ok || u.Err != io.EOF || !written.Load() || first.Load() {
		return org, err
	}
	// Failed dials consume the HTTP budget without sending the query.
	// Don't recover if a previous attempt already got a connection.
	if attempts.Load() > maxRetries || connections.Load() != 1 {
		return org, err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return nil, context.DeadlineExceeded
	}
	opts.Transport = &fly.Transport{UnderlyingTransport: orgRecoveryTransport{base}}

	return flyutil.NewClientFromOptions(ctx, opts).GetOrganizationBySlug(ctx, slug)
}

// WithoutHTTPRetries disables rehttp, but fly-go also retries a query
// on ECONNRESET, even while reading the response body. Keep that cause
// opaque to errors.Is while retaining the message and diagnostic types.
type orgRecoveryTransport struct{ base http.RoundTripper }
type orgRecoveryBody struct{ io.ReadCloser }
type finalOrgError struct{ error }

func (e finalOrgError) As(target any) bool { return errors.As(e.error, target) }

func finalOrgResult(err error) error {
	if _, ok := errors.AsType[syscall.Errno](err); !ok {
		return err
	}

	return finalOrgError{err}
}

func (t orgRecoveryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Response != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, errors.New("organization lookup retry limit reached")
	}
	req = req.Clone(req.Context())
	req.GetBody = nil // HTTP/2 must not rewind a written POST either.
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, finalOrgResult(err)
	}
	resp.Body = orgRecoveryBody{resp.Body}

	return resp, nil
}

func (b orgRecoveryBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)

	return n, finalOrgResult(err)
}
