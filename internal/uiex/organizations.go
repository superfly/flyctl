package uiex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"time"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/tracing"
)

type Organization struct {
	ID                       string        `json:"id"`
	InternalNumericID        uint64        `json:"internal_numeric_id"`
	Slug                     string        `json:"slug"`
	RawSlug                  string        `json:"raw_slug"`
	PaidPlan                 bool          `json:"paid_plan"`
	Personal                 bool          `json:"personal"`
	BillingStatus            BillingStatus `json:"billing_status"`
	ProvisionsBetaExtensions bool          `json:"provisions_beta_extensions"`
	Name                     string        `json:"name"`
	Billable                 bool          `json:"billable"`
	RemoteBuilderImage       string        `json:"remote_builder_image"`
}

type BillingStatus string

const (
	BillingStatusBillingSuspended        BillingStatus = "BILLING_SUSPENDED"
	BillingStatusCreditsExhausted        BillingStatus = "CREDITS_EXHAUSTED"
	BillingStatusCurrent                 BillingStatus = "CURRENT"
	BillingStatusDelinquent              BillingStatus = "DELINQUENT"
	BillingStatusPastDue                 BillingStatus = "PAST_DUE"
	BillingStatusPrepaidCreditsExhausted BillingStatus = "PREPAID_CREDITS_EXHAUSTED"
	BillingStatusSourceRequired          BillingStatus = "SOURCE_REQUIRED"
	BillingStatusSpendLimitReached       BillingStatus = "SPEND_LIMIT_REACHED"
	BillingStatusSuspended               BillingStatus = "SUSPENDED"
	BillingStatusTrialActive             BillingStatus = "TRIAL_ACTIVE"
	BillingStatusTrialEnded              BillingStatus = "TRIAL_ENDED"
)

func (c *Client) ListOrganizations(ctx context.Context, admin bool) ([]Organization, error) {
	return c.listOrganizations(ctx, admin, 5*time.Second)
}

// Use a new pool only for the recovery GET. In particular, canceling an
// HTTP/2 stream leaves the connection eligible for another request.
type listRetryKey struct{}
type listAttempt struct {
	requests int
	fresh    bool
}
type listTransport struct{ base http.RoundTripper }

func (t listTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	a, _ := r.Context().Value(listRetryKey{}).(*listAttempt)
	if a == nil {
		return t.base.RoundTrip(r)
	}
	a.requests++
	if a.fresh {
		if tr, ok := t.base.(*http.Transport); ok {
			isolated := tr.Clone()
			isolated.DisableKeepAlives = true
			return isolated.RoundTrip(r)
		}
	}

	return t.base.RoundTrip(r)
}

func (c *Client) listOrganizations(ctx context.Context, admin bool, attempt time.Duration) ([]Organization, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*attempt)
	defer cancel()
	url := fmt.Sprintf("%s/api/v1/organizations?admin=%t", c.baseUrl, admin)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+config.FromContext(ctx).Tokens.GraphQL())
	req.Header.Set("Content-Type", "application/json")

	read := func(ctx context.Context) ([]byte, error) {
		res, err := c.httpClient.Do(req.Clone(ctx))
		if err != nil {
			// The retry transport can return "request canceled" instead
			// of the context error while stopping a pending request.
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(res.Body)
			return nil, fmt.Errorf("failed to list organizations (status %d): %s", res.StatusCode, string(body))
		}
		body, err := io.ReadAll(res.Body)
		if err != nil {
			return nil, fmt.Errorf("failed to read response body: %w", err)
		}

		return body, nil
	}
	first, stop := context.WithTimeout(ctx, attempt)
	// Keep the normal DNS and gateway retry policy. Do not stack a new
	// recovery attempt on top of a transport retry or redirect.
	initial := new(listAttempt)
	body, err := read(context.WithValue(first, listRetryKey{}, initial))
	stop()
	if initial.requests <= 1 && ctx.Err() == nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)) {
		body, err = read(context.WithValue(fly.WithoutHTTPRetries(ctx), listRetryKey{}, &listAttempt{fresh: true}))
	}
	if err != nil {
		return nil, err
	}
	var response struct {
		Organizations []Organization `json:"organizations"`
	}
	if err = json.Unmarshal(body, &response); err != nil {
		return nil, fmt.Errorf("failed to decode response, please try again: %w", err)
	}

	return response.Organizations, nil
}

func (c *Client) GetOrganization(ctx context.Context, orgSlug string) (result *Organization, retErr error) {
	var err error

	var response struct {
		Organization Organization `json:"organization"`
	}

	cfg := config.FromContext(ctx)
	url := fmt.Sprintf("%s/api/v1/organizations/%s", c.baseUrl, neturl.PathEscape(orgSlug))

	ctx, lookup := tracing.StartLookup(ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Add("Authorization", "Bearer "+cfg.Tokens.GraphQL())
	req.Header.Add("Content-Type", "application/json")

	decision, phase := "no_initial_eof", "request"
	defer func() { lookup.Finish(ctx, "organization", decision, phase, retErr) }()
	res, err := c.httpClient.Do(req)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		decision = "context_done"
		if ctx.Err() == nil {
			decision = "attempted"
			res, err = c.httpClient.Do(req.Clone(ctx))
		}
	}

	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	phase = "body"

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}
	if ctx.Err() == nil && (res.StatusCode == http.StatusBadGateway ||
		res.StatusCode == http.StatusServiceUnavailable ||
		res.StatusCode == http.StatusGatewayTimeout) {
		res.Body.Close()
		phase = "request"
		res, err = c.httpClient.Do(req.Clone(ctx))
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		phase = "body"
		body, err = io.ReadAll(res.Body)
		if err != nil {
			return nil, fmt.Errorf("failed to read response body: %w", err)
		}
	}

	phase = "response"
	switch res.StatusCode {
	case http.StatusOK:
		if err = json.Unmarshal(body, &response); err != nil {
			return nil, fmt.Errorf("failed to decode response, please try again: %w", err)
		}

		return &response.Organization, nil
	default:
		return nil, &organizationStatusError{
			msg:    fmt.Sprintf("failed to get organization %s (status %d): %s", orgSlug, res.StatusCode, string(body)),
			status: res.StatusCode,
		}
	}
}

// ErrOrganizationNotFound matches, with errors.Is, a GetOrganization error for
// an organization the API doesn't know or won't show this user (HTTP 404).
var ErrOrganizationNotFound = errors.New("organization not found")

type organizationStatusError struct {
	msg    string
	status int
}

func (e *organizationStatusError) Error() string { return e.msg }

func (e *organizationStatusError) Is(target error) bool {
	return target == ErrOrganizationNotFound && e.status == http.StatusNotFound
}

// GetID returns the organization's GraphQL global ID. Together with GetSlug it
// lets an Organization stand in wherever an org is needed for GraphQL
// mutations such as SSH certificate issuance.
func (o *Organization) GetID() string {
	return o.ID
}

// GetSlug returns the organization's slug as the API reports it to this user,
// which is "personal" for their personal organization.
func (o *Organization) GetSlug() string {
	return o.Slug
}
