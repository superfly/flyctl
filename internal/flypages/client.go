// Package flypages is a client for the Fly Pages API: static sites, their
// deploys, custom domains, backends and edge rules.
package flypages

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/requestauth"
)

// Client calls the Fly Pages API as one organization.
type Client struct {
	baseURL   *url.URL
	auth      string
	org       string
	userAgent string

	// api sends JSON requests, retrying transient failures.
	api *http.Client
	// upload sends request bodies that are streamed from disk and so can't be
	// replayed: archives to the API and blobs to presigned storage URLs.
	upload *http.Client
}

// Options configure a Client.
type Options struct {
	// BaseURL is the API's base URL, e.g. https://flypages-api.fly.dev.
	BaseURL string
	// Authorization is the full Authorization header value, e.g. "Bearer <token>".
	Authorization string
	// Org is the organization slug sent as the Fly-Org header. A token that
	// can act for several organizations needs it.
	Org string
	// Transport is the base transport; nil means http.DefaultTransport.
	Transport http.RoundTripper
	// UserAgent defaults to flyctl's.
	UserAgent string
}

// New returns a client for the API at opts.BaseURL.
func New(ctx context.Context, opts Options) (*Client, error) {
	base, err := url.Parse(strings.TrimRight(opts.BaseURL, "/"))
	if err != nil || base.Scheme == "" || base.Host == "" {
		return nil, fmt.Errorf("invalid Fly Pages API URL %q", opts.BaseURL)
	}

	transport := requestauth.Transport(opts.Transport)
	api, err := fly.NewHTTPClient(logger.MaybeFromContext(ctx), transport)
	if err != nil {
		return nil, fmt.Errorf("flypages: can't set up HTTP client: %w", err)
	}

	ua := opts.UserAgent
	if ua == "" {
		ua = buildinfo.UserAgent()
	}

	return &Client{
		baseURL:   base,
		auth:      opts.Authorization,
		org:       opts.Org,
		userAgent: ua,
		api:       api,
		upload:    &http.Client{Transport: transport},
	}, nil
}

// BaseURL is the API's base URL.
func (c *Client) BaseURL() string { return c.baseURL.String() }

// OrgSlug is the organization slug the client sends, if one was given.
func (c *Client) OrgSlug() string { return c.org }

// Error is a non-2xx API response.
type Error struct {
	// Status is the HTTP status code.
	Status int
	// Code is the machine-readable error code, when the API gave one.
	Code string
	// Message is the human-readable error.
	Message string
	// Fix is a suggested remedy, when the API gave one.
	Fix string
	// Orgs lists the organizations the token can act for (org_required only).
	Orgs []string
	// Violations lists files over a size limit (deploys only).
	Violations []Violation
	// LimitsDoc links the published limits.
	LimitsDoc string
	// Body is the raw response body.
	Body []byte
}

// Violation is a file a deploy refused for its size or type.
type Violation struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Limit  int64  `json:"limit"`
	Reason string `json:"reason"`
	Type   string `json:"type"`
}

func (e *Error) Error() string {
	msg := e.Message
	switch {
	case msg != "" && e.Code != "" && e.Code != msg:
		msg = fmt.Sprintf("%s (%s)", msg, e.Code)
	case msg == "" && e.Code != "":
		msg = e.Code
	case msg == "":
		msg = strings.TrimSpace(string(e.Body))
	}
	if msg == "" {
		msg = fmt.Sprintf("HTTP %d %s", e.Status, http.StatusText(e.Status))
	}
	if e.Fix != "" {
		msg += "\n  " + e.Fix
	}
	if len(e.Violations) > 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "%d file(s) are over a limit:\n", len(e.Violations))
		for _, v := range e.Violations {
			if v.Reason == "media" {
				fmt.Fprintf(&b, "  %s  %s, %s (media limit %s)\n", v.Path, v.Type, HumanBytes(v.Size), HumanBytes(v.Limit))
			} else {
				fmt.Fprintf(&b, "  %s  %s (limit %s)\n", v.Path, HumanBytes(v.Size), HumanBytes(v.Limit))
			}
		}
		b.WriteString(ObjectStorageHint)
		if e.LimitsDoc != "" {
			b.WriteString("\nLimits: " + e.LimitsDoc)
		}
		msg = b.String()
	}

	return msg
}

// Error codes the client relies on.
const (
	CodeOrgRequired  = "org_required"
	CodeUnauthorized = "unauthorized"
	CodeSiteNotFound = "site_not_found"
	CodeNotFound     = "not_found"
)

// IsCode reports whether err is an API error with the given code.
func IsCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

var codeLike = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)+$`)

// parseError builds an Error from a response. The API isn't consistent yet:
// most errors are {"error": "<message>"}, the auth layer and deploy jobs add
// "error_code", rules use "code", and backends put a code in "error" with the
// message in "message".
func parseError(status int, body []byte) *Error {
	e := &Error{Status: status, Body: body}

	var raw struct {
		Error      string      `json:"error"`
		ErrorCode  string      `json:"error_code"`
		Code       string      `json:"code"`
		Message    string      `json:"message"`
		Fix        string      `json:"fix"`
		Orgs       []string    `json:"orgs"`
		Violations []Violation `json:"violations"`
		LimitsDoc  string      `json:"limits_doc"`
	}
	if json.Unmarshal(body, &raw) != nil {
		return e
	}

	e.Code = raw.ErrorCode
	if e.Code == "" {
		e.Code = raw.Code
	}
	e.Message = raw.Message
	switch {
	case e.Message == "" && e.Code == "" && codeLike.MatchString(raw.Error):
		e.Code = raw.Error
	case e.Message == "":
		e.Message = raw.Error
	case e.Code == "":
		e.Code = raw.Error
	}
	if e.Code == "" && status == http.StatusNotFound && strings.Contains(e.Message, "not found") {
		e.Code = CodeNotFound
	}
	e.Fix = raw.Fix
	e.Orgs = raw.Orgs
	e.Violations = raw.Violations
	e.LimitsDoc = raw.LimitsDoc

	return e
}

func (c *Client) url(path string, q url.Values) string {
	u := c.baseURL.String() + path
	if len(q) > 0 {
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		u += sep + q.Encode()
	}

	return u
}

func (c *Client) newRequest(ctx context.Context, method, u string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if c.auth != "" {
		req.Header.Set("Authorization", c.auth)
	}
	if c.org != "" {
		req.Header.Set("Fly-Org", c.org)
	}
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Accept", "application/json")

	return req, nil
}

// do sends a JSON request and decodes a JSON response into out, which may be
// nil or a *json.RawMessage.
func (c *Client) do(ctx context.Context, method, path string, q url.Values, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}

	req, err := c.newRequest(ctx, method, c.url(path, q), body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	return c.send(c.api, req, out)
}

func (c *Client) send(hc *http.Client, req *http.Request, out any) error {
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("reading response: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		return parseError(resp.StatusCode, b)
	}
	if out == nil {
		return nil
	}
	if raw, ok := out.(*json.RawMessage); ok {
		*raw = append((*raw)[:0], b...)
		return nil
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("decoding %s %s response: %w", req.Method, req.URL.Path, err)
	}

	return nil
}

// sitePath is /v1/sites/<id><suffix>.
func sitePath(id, suffix string) string {
	return "/v1/sites/" + url.PathEscape(id) + suffix
}

// pollInterval is how often deploy and domain status are polled. A var so
// tests can shorten it.
var pollInterval = 1500 * time.Millisecond

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
