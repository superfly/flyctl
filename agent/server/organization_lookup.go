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

	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/tracing"
)

// Only establishment can repeat this read. Keep the token selection and
// deadline fixed, and don't give a gateway response another HTTP attempt.
func (s *session) establishOrg(ctx context.Context, slug string) (*fly.Organization, error) {
	ctx = fly.WithoutHTTPRetries(ctx)
	opts := fly.ClientOptions{Tokens: s.getTokens().Copy()}
	var attempts atomic.Int32
	var written, first atomic.Bool
	hooks := &httptrace.ClientTrace{
		GetConn:              func(string) { attempts.Add(1) },
		WroteRequest:         func(info httptrace.WroteRequestInfo) { written.Store(info.Err == nil) },
		GotFirstResponseByte: func() { first.Store(true) },
	}
	client := flyutil.NewClientFromOptions(ctx, opts)
	org, err := client.GetOrganizationBySlug(httptrace.WithClientTrace(ctx, hooks), slug)
	// An empty response body also decodes as EOF. Require a transport
	// EOF after writing the first request and before any response bytes.
	u, ok := errors.AsType[*url.Error](err)
	if !ok || u.Err != io.EOF || attempts.Load() != 1 || !written.Load() || first.Load() {
		return org, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return nil, context.DeadlineExceeded
	}
	opts.Transport = &fly.Transport{UnderlyingTransport: orgRecoveryTransport{}}

	return flyutil.NewClientFromOptions(ctx, opts).GetOrganizationBySlug(ctx, slug)
}

// WithoutHTTPRetries disables rehttp, but fly-go also retries a query
// on ECONNRESET, even while reading the response body. Keep that cause
// opaque to errors.Is while retaining the message and diagnostic types.
type orgRecoveryTransport struct{}
type orgRecoveryBody struct{ io.ReadCloser }
type finalOrgError struct{ error }

func (e finalOrgError) As(target any) bool { return errors.As(e.error, target) }

func finalOrgResult(err error) error {
	if _, ok := errors.AsType[syscall.Errno](err); !ok {
		return err
	}

	return finalOrgError{err}
}

func (orgRecoveryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Response != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, errors.New("organization lookup retry limit reached")
	}
	req = req.Clone(req.Context())
	req.GetBody = nil // HTTP/2 must not rewind a written POST either.
	resp, err := tracing.NewAPITransport(http.DefaultTransport).RoundTrip(req)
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
