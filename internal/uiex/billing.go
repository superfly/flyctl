package uiex

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	fly "github.com/superfly/fly-go"

	"github.com/superfly/flyctl/internal/config"
)

type BillingError struct {
	StatusCode int
	Message    string
	// Link says how Link (MPP) can pay when Stripe Checkout can't.
	Link       *string
	RetryAfter time.Duration
	// NoAccess is a 404 from Fly.io's token check, not from the billing routes.
	NoAccess bool
}

func (e *BillingError) Error() string {
	return e.Message
}

type BillingCredit struct {
	Kind           string     `json:"kind"`
	Name           string     `json:"name"`
	RemainingCents int        `json:"remaining_cents"`
	GrantedCents   *int       `json:"granted_cents"`
	ExpiresAt      *time.Time `json:"expires_at"`
}

type BillingPeriod struct {
	Start           time.Time `json:"start"`
	End             time.Time `json:"end"`
	UsageCents      int       `json:"usage_cents"`
	CreditUsedCents int       `json:"credit_used_cents"`
	TotalCents      int       `json:"total_cents"`
}

type SpendAlert struct {
	AmountCents        int  `json:"amount_cents"`
	ApproachingCents   int  `json:"approaching_cents"`
	Reached            bool `json:"reached"`
	ApproachingReached bool `json:"approaching_reached"`
}

type BillingPurchase struct {
	Checkout bool    `json:"checkout"`
	Link     *string `json:"link"`
}

type BillingSummary struct {
	Organization        string          `json:"organization"`
	BilledByParent      bool            `json:"billed_by_parent"`
	Plan                *string         `json:"plan"`
	Credits             []BillingCredit `json:"credits"`
	Period              *BillingPeriod  `json:"period"`
	SpendAlertAvailable bool            `json:"spend_alert_available"`
	SpendAlert          *SpendAlert     `json:"spend_alert"`
	Purchase            BillingPurchase `json:"purchase"`
	Unavailable         []string        `json:"unavailable"`
}

type InvoiceLineItem struct {
	Name       string   `json:"name"`
	Type       string   `json:"type"`
	Quantity   *float64 `json:"quantity"`
	TotalCents int      `json:"total_cents"`
}

type UpcomingInvoice struct {
	Organization    string            `json:"organization"`
	PeriodStart     time.Time         `json:"period_start"`
	PeriodEnd       time.Time         `json:"period_end"`
	LineItems       []InvoiceLineItem `json:"line_items"`
	UsageCents      int               `json:"usage_cents"`
	CreditUsedCents int               `json:"credit_used_cents"`
	TotalCents      int               `json:"total_cents"`
}

type CreditCheckout struct {
	ID          string     `json:"id"`
	URL         string     `json:"url,omitempty"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	Status      string     `json:"status,omitempty"`
	Credit      string     `json:"credit,omitempty"`
	AmountCents int        `json:"amount_cents"`
}

type BillingCostItem struct {
	Name       string             `json:"name"`
	Quantity   *float64           `json:"quantity"`
	Total      float64            `json:"total"`
	AppInfo    *BillingCostApp    `json:"app_info"`
	SpriteInfo *BillingCostSprite `json:"sprite_info"`
}

type BillingCostApp struct {
	Name string `json:"name"`
}

type BillingCostSprite struct {
	Name   string `json:"name"`
	Shared bool   `json:"shared"`
}

type BillingCosts struct {
	TotalCost float64           `json:"total_cost"`
	LineItems []BillingCostItem `json:"line_items"`
}

func (c *Client) GetBillingSummary(ctx context.Context, orgSlug string) (*BillingSummary, error) {
	var out BillingSummary
	if err := c.billingDo(ctx, http.MethodGet, orgBillingPath(orgSlug, ""), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) GetUpcomingInvoice(ctx context.Context, orgSlug string) (*UpcomingInvoice, error) {
	var out UpcomingInvoice
	if err := c.billingDo(ctx, http.MethodGet, orgBillingPath(orgSlug, "/upcoming_invoice"), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

type spendAlertResponse struct {
	SpendAlert *SpendAlert `json:"spend_alert"`
}

// GetSpendAlert returns the org's spend alert, or nil when it has none.
func (c *Client) GetSpendAlert(ctx context.Context, orgSlug string) (*SpendAlert, error) {
	var out spendAlertResponse
	if err := c.billingDo(ctx, http.MethodGet, orgBillingPath(orgSlug, "/spend_alert"), nil, &out); err != nil {
		return nil, err
	}
	return out.SpendAlert, nil
}

func (c *Client) SetSpendAlert(ctx context.Context, orgSlug string, amountCents int) (*SpendAlert, error) {
	var out spendAlertResponse
	in := map[string]int{"amount_cents": amountCents}
	if err := c.billingDo(ctx, http.MethodPut, orgBillingPath(orgSlug, "/spend_alert"), in, &out); err != nil {
		return nil, err
	}

	return out.SpendAlert, nil
}

func (c *Client) ClearSpendAlert(ctx context.Context, orgSlug string) error {
	return c.billingDo(ctx, http.MethodDelete, orgBillingPath(orgSlug, "/spend_alert"), nil, nil)
}

func (c *Client) CreateCreditCheckout(ctx context.Context, orgSlug string, amountCents int) (*CreditCheckout, error) {
	var out CreditCheckout
	in := map[string]int{"amount_cents": amountCents}
	if err := c.billingDo(ctx, http.MethodPost, orgBillingPath(orgSlug, "/credit_checkouts"), in, &out); err != nil {
		return nil, err
	}

	return &out, nil
}

func (c *Client) GetCreditCheckout(ctx context.Context, orgSlug, id string) (*CreditCheckout, error) {
	var out CreditCheckout
	path := orgBillingPath(orgSlug, "/credit_checkouts/"+url.PathEscape(id))
	if err := c.billingDo(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}

	return &out, nil
}

// GetBillingCosts returns nil and how long to wait while Fly.io gathers the costs.
func (c *Client) GetBillingCosts(ctx context.Context, orgSlug string, start, end time.Time, groupBy string) (*BillingCosts, time.Duration, error) {
	query := url.Values{
		"start_date": {start.Format(time.DateOnly)},
		"end_date":   {end.Format(time.DateOnly)},
		"group_by":   {groupBy},
	}
	res, err := c.billingRequest(ctx, http.MethodGet, orgBillingPath(orgSlug, "/costs")+"?"+query.Encode(), nil)
	if err != nil {
		return nil, 0, err
	}

	switch res.StatusCode {
	case http.StatusOK:
		var out struct {
			Data struct {
				Summary struct {
					TotalCost float64 `json:"total_cost"`
				} `json:"summary"`
				LineItems []BillingCostItem `json:"line_items"`
			} `json:"data"`
		}
		if err := json.Unmarshal(res.Body, &out); err != nil {
			return nil, 0, fmt.Errorf("failed to decode response, please try again: %w", err)
		}

		return &BillingCosts{TotalCost: out.Data.Summary.TotalCost, LineItems: out.Data.LineItems}, 0, nil
	case http.StatusAccepted:
		return nil, retryAfter(res, 5*time.Second), nil
	default:
		return nil, 0, billingError(res)
	}
}

func orgBillingPath(orgSlug, rest string) string {
	return "/api/v1/organizations/" + url.PathEscape(orgSlug) + "/billing" + rest
}

func (c *Client) billingDo(ctx context.Context, method, path string, in, out any) error {
	res, err := c.billingRequest(ctx, method, path, in)
	if err != nil {
		return err
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return billingError(res)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(res.Body, out); err != nil {
		return fmt.Errorf("failed to decode response, please try again: %w", err)
	}

	return nil
}

func withHeader(name, value string) func(*http.Request) {
	return func(req *http.Request) { req.Header.Set(name, value) }
}

type billingResponse struct {
	Method     string
	StatusCode int
	Header     http.Header
	Body       []byte
}

func (c *Client) billingRequest(ctx context.Context, method, path string, in any, opts ...func(*http.Request)) (*billingResponse, error) {
	var reqBody io.Reader
	if in != nil {
		var buf bytes.Buffer
		if err := json.NewEncoder(&buf).Encode(in); err != nil {
			return nil, fmt.Errorf("failed to encode request: %w", err)
		}
		reqBody = &buf
	}

	ctx = fly.WithoutHTTPRetries(ctx)

	req, err := http.NewRequestWithContext(ctx, method, c.billingBaseUrl.String()+path, reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+config.FromContext(ctx).Tokens.GraphQL())
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, opt := range opts {
		opt(req)
	}

	client := *c.httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	return &billingResponse{Method: method, StatusCode: res.StatusCode, Header: res.Header, Body: body}, nil
}

func billingError(res *billingResponse) error {
	var out struct {
		Error  string `json:"error"`
		Detail string `json:"detail"`
		Errors struct {
			Detail string `json:"detail"`
		} `json:"errors"`
		Link *string `json:"link"`
	}
	_ = json.Unmarshal(res.Body, &out)

	noAccess := res.StatusCode == http.StatusNotFound && out.Error == "" && out.Detail == ""
	message := cmp.Or(out.Error, out.Detail)
	switch {
	case noAccess && res.Method == http.MethodGet:
		message = "This token has no access to the organization's billing"
	case noAccess:
		message = "Only the organization's admins can change its billing, and this token can't. Log in as an admin (fly auth login) and try again"
	case message == "":
		message = cmp.Or(out.Errors.Detail, fmt.Sprintf("Fly.io answered %d: %s", res.StatusCode, bytes.TrimSpace(res.Body)))
	}

	return &BillingError{
		StatusCode: res.StatusCode,
		Message:    message,
		Link:       out.Link,
		RetryAfter: retryAfter(res, 0),
		NoAccess:   noAccess,
	}
}

func retryAfter(res *billingResponse, fallback time.Duration) time.Duration {
	if seconds, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil && seconds > 0 {
		return time.Duration(min(seconds, 3600)) * time.Second
	}
	return fallback
}
