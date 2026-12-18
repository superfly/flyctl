package flypages

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

// decodeRaw keeps the raw response and decodes it into out. Commands print
// the raw form with --json, so fields this client doesn't know survive.
func (c *Client) decodeRaw(ctx context.Context, method, path string, q url.Values, in, out any) (json.RawMessage, error) {
	var raw json.RawMessage
	if err := c.do(ctx, method, path, q, in, &raw); err != nil {
		return nil, err
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return nil, fmt.Errorf("decoding %s response: %w", path, err)
		}
	}

	return raw, nil
}

// OrgInfo is the organization the API resolved the caller to.
type OrgInfo struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
}

// CurrentOrg returns the organization the caller acts as.
func (c *Client) CurrentOrg(ctx context.Context) (*OrgInfo, error) {
	var out OrgInfo
	if err := c.do(ctx, http.MethodGet, "/v1/org", nil, nil, &out); err != nil {
		return nil, err
	}

	return &out, nil
}

// ListSites lists the organization's sites.
func (c *Client) ListSites(ctx context.Context) ([]Site, error) {
	var out struct {
		Sites []Site `json:"sites"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/sites", nil, nil, &out); err != nil {
		return nil, err
	}

	return out.Sites, nil
}

// FindSite returns the site with this name or subdomain. Its error has code
// site_not_found when there is none.
func (c *Client) FindSite(ctx context.Context, name string) (*Site, error) {
	sites, err := c.ListSites(ctx)
	if err != nil {
		return nil, err
	}
	for i := range sites {
		if sites[i].Name == name || sites[i].Subdomain == name {
			return &sites[i], nil
		}
	}

	return nil, &Error{
		Status:  http.StatusNotFound,
		Code:    CodeSiteNotFound,
		Message: fmt.Sprintf("no site named %q in this organization (deploy it first?)", name),
	}
}

// GetSite returns a site and its deployments, newest first.
func (c *Client) GetSite(ctx context.Context, id string) (*SiteDetail, error) {
	var out SiteDetail
	if err := c.do(ctx, http.MethodGet, sitePath(id, ""), nil, nil, &out); err != nil {
		return nil, err
	}

	return &out, nil
}

// Rollback makes a retained deployment live.
func (c *Client) Rollback(ctx context.Context, siteID, deploymentID string) (*RollbackResult, error) {
	var out RollbackResult
	in := map[string]string{"deployment_id": deploymentID}
	if err := c.do(ctx, http.MethodPost, sitePath(siteID, "/rollback"), nil, in, &out); err != nil {
		return nil, err
	}

	return &out, nil
}

// Analytics returns a site's request counts over the last days.
func (c *Client) Analytics(ctx context.Context, siteID string, days, limit int) (*Analytics, json.RawMessage, error) {
	q := url.Values{}
	q.Set("days", strconv.Itoa(days))
	q.Set("limit", strconv.Itoa(limit))
	var out struct {
		Analytics Analytics `json:"analytics"`
	}
	raw, err := c.decodeRaw(ctx, http.MethodGet, sitePath(siteID, "/analytics"), q, nil, &out)
	if err != nil {
		return nil, nil, err
	}

	return &out.Analytics, raw, nil
}

// Usage returns the organization's usage against its plan.
func (c *Client) Usage(ctx context.Context) (*Usage, json.RawMessage, error) {
	var out Usage
	raw, err := c.decodeRaw(ctx, http.MethodGet, "/v1/usage", nil, nil, &out)
	if err != nil {
		return nil, nil, err
	}

	return &out, raw, nil
}

// Limits returns the published plan limits (GET /limits.json).
func (c *Client) Limits(ctx context.Context) (json.RawMessage, error) {
	var raw json.RawMessage
	if err := c.do(ctx, http.MethodGet, "/limits.json", nil, nil, &raw); err != nil {
		return nil, err
	}

	return raw, nil
}

// SetVisibility makes a site "public" or "private". Making it private (again)
// mints a new access token, returned once on the site.
func (c *Client) SetVisibility(ctx context.Context, siteID, visibility string) (*Site, json.RawMessage, error) {
	var out struct {
		Site Site `json:"site"`
	}
	in := map[string]string{"visibility": visibility}
	raw, err := c.decodeRaw(ctx, http.MethodPost, sitePath(siteID, "/visibility"), nil, in, &out)
	if err != nil {
		return nil, nil, err
	}

	return &out.Site, raw, nil
}

// UpdateSettings changes site settings; a nil value resets one to its default.
func (c *Client) UpdateSettings(ctx context.Context, siteID string, settings map[string]any) (*Site, json.RawMessage, error) {
	var out struct {
		Site Site `json:"site"`
	}
	raw, err := c.decodeRaw(ctx, http.MethodPost, sitePath(siteID, "/settings"), nil, settings, &out)
	if err != nil {
		return nil, nil, err
	}

	return &out.Site, raw, nil
}

// AddDomain attaches a custom domain and returns the DNS records to set.
func (c *Client) AddDomain(ctx context.Context, siteID, hostname string) (*Domain, error) {
	var out struct {
		Domain Domain `json:"domain"`
	}
	in := map[string]string{"hostname": hostname}
	if err := c.do(ctx, http.MethodPost, sitePath(siteID, "/domains"), nil, in, &out); err != nil {
		return nil, err
	}

	return &out.Domain, nil
}

// ListDomains lists a site's custom domains.
func (c *Client) ListDomains(ctx context.Context, siteID string) ([]Domain, error) {
	var out struct {
		Domains []Domain `json:"domains"`
	}
	if err := c.do(ctx, http.MethodGet, sitePath(siteID, "/domains"), nil, nil, &out); err != nil {
		return nil, err
	}

	return out.Domains, nil
}

// GetDomain returns one custom domain, rechecking its certificate.
func (c *Client) GetDomain(ctx context.Context, siteID, domainID string) (*Domain, error) {
	var out struct {
		Domain Domain `json:"domain"`
	}
	if err := c.do(ctx, http.MethodGet, sitePath(siteID, "/domains/"+url.PathEscape(domainID)), nil, nil, &out); err != nil {
		return nil, err
	}

	return &out.Domain, nil
}

// DeleteDomain detaches a custom domain.
func (c *Client) DeleteDomain(ctx context.Context, siteID, domainID string) error {
	return c.do(ctx, http.MethodDelete, sitePath(siteID, "/domains/"+url.PathEscape(domainID)), nil, nil, nil)
}

// ConnectBackend sets the backend at the request's prefix. The request is
// sent as is: see `fly pages backend connect` for the modes and their fields.
func (c *Client) ConnectBackend(ctx context.Context, siteID string, req map[string]any) (*Backend, error) {
	var out struct {
		Backend Backend `json:"backend"`
	}
	if err := c.do(ctx, http.MethodPost, sitePath(siteID, "/backend"), nil, req, &out); err != nil {
		return nil, err
	}

	return &out.Backend, nil
}

// DisconnectBackend removes the backend at prefix, or every backend when
// prefix is "".
func (c *Client) DisconnectBackend(ctx context.Context, siteID, prefix string) error {
	q := url.Values{}
	if prefix != "" {
		q.Set("prefix", prefix)
	}

	return c.do(ctx, http.MethodDelete, sitePath(siteID, "/backend"), q, nil, nil)
}

// VerifyBackends rechecks the backend at prefix, or every backend.
func (c *Client) VerifyBackends(ctx context.Context, siteID, prefix string) ([]Backend, error) {
	q := url.Values{}
	if prefix != "" {
		q.Set("prefix", prefix)
	}
	var out struct {
		Backends []Backend `json:"backends"`
	}
	if err := c.do(ctx, http.MethodPost, sitePath(siteID, "/backend/verify"), q, nil, &out); err != nil {
		return nil, err
	}

	return out.Backends, nil
}

// RotateBackendSecret replaces the shared secret of the backend at prefix.
func (c *Client) RotateBackendSecret(ctx context.Context, siteID, prefix string) (*Backend, error) {
	var out struct {
		Backend Backend `json:"backend"`
	}
	in := map[string]string{"prefix": prefix}
	if err := c.do(ctx, http.MethodPost, sitePath(siteID, "/backend/rotate-secret"), nil, in, &out); err != nil {
		return nil, err
	}

	return &out.Backend, nil
}

// ListRules returns a site's overrides and the rules of its live deployment,
// or of deploymentID when it isn't "".
func (c *Client) ListRules(ctx context.Context, siteID, deploymentID string) (*RuleSet, json.RawMessage, error) {
	q := url.Values{}
	if deploymentID != "" {
		q.Set("deployment_id", deploymentID)
	}
	var out RuleSet
	raw, err := c.decodeRaw(ctx, http.MethodGet, sitePath(siteID, "/rules"), q, nil, &out)
	if err != nil {
		return nil, nil, err
	}

	return &out, raw, nil
}

// CreateOverride adds an urgent block or allow, checked before the deploy's rules.
func (c *Client) CreateOverride(ctx context.Context, siteID string, req map[string]any) (*EdgeRule, json.RawMessage, error) {
	var out struct {
		Override EdgeRule `json:"override"`
	}
	raw, err := c.decodeRaw(ctx, http.MethodPost, sitePath(siteID, "/rules/overrides"), nil, req, &out)
	if err != nil {
		return nil, nil, err
	}

	return &out.Override, raw, nil
}

// SetOverrideMode switches one override between "log" and "enforce".
func (c *Client) SetOverrideMode(ctx context.Context, siteID, overrideID, mode string) (*EdgeRule, json.RawMessage, error) {
	var out struct {
		Override EdgeRule `json:"override"`
	}
	in := map[string]string{"mode": mode}
	raw, err := c.decodeRaw(ctx, http.MethodPatch, sitePath(siteID, "/rules/overrides/"+url.PathEscape(overrideID)), nil, in, &out)
	if err != nil {
		return nil, nil, err
	}

	return &out.Override, raw, nil
}

// DeleteOverrides removes the override with this id or, with ip, every block
// override aimed at exactly that address.
func (c *Client) DeleteOverrides(ctx context.Context, siteID, overrideID, ip string) ([]EdgeRule, json.RawMessage, error) {
	path := sitePath(siteID, "/rules/overrides")
	q := url.Values{}
	if overrideID != "" {
		path += "/" + url.PathEscape(overrideID)
	} else {
		q.Set("ip", ip)
	}
	var out struct {
		Deleted []EdgeRule `json:"deleted"`
	}
	raw, err := c.decodeRaw(ctx, http.MethodDelete, path, q, nil, &out)
	if err != nil {
		return nil, nil, err
	}

	return out.Deleted, raw, nil
}

// RuleStats counts each rule's matches over the last days.
func (c *Client) RuleStats(ctx context.Context, siteID string, days int) (*RuleStats, json.RawMessage, error) {
	q := url.Values{}
	q.Set("days", strconv.Itoa(days))
	var out RuleStats
	raw, err := c.decodeRaw(ctx, http.MethodGet, sitePath(siteID, "/rules/stats"), q, nil, &out)
	if err != nil {
		return nil, nil, err
	}

	return &out, raw, nil
}

// CheckRules compiles a _rules file the way a deploy would, without deploying.
func (c *Client) CheckRules(ctx context.Context, content string) (*RulesCheck, json.RawMessage, error) {
	var out RulesCheck
	in := map[string]string{"content": content}
	raw, err := c.decodeRaw(ctx, http.MethodPost, "/v1/rules/check", nil, in, &out)
	if err != nil {
		return nil, nil, err
	}

	return &out, raw, nil
}

// ClientClasses lists the client classes rules can match.
func (c *Client) ClientClasses(ctx context.Context) (*ClientClasses, json.RawMessage, error) {
	var out ClientClasses
	raw, err := c.decodeRaw(ctx, http.MethodGet, "/v1/client-classes", nil, nil, &out)
	if err != nil {
		return nil, nil, err
	}

	return &out, raw, nil
}

// CheckConfig converts Netlify/Vercel config files (name → content) with the
// deploy's compiler.
func (c *Client) CheckConfig(ctx context.Context, files map[string]string) (*ConfigCheck, json.RawMessage, error) {
	var out ConfigCheck
	in := map[string]any{"files": files}
	raw, err := c.decodeRaw(ctx, http.MethodPost, "/v1/config/check", nil, in, &out)
	if err != nil {
		return nil, nil, err
	}

	return &out, raw, nil
}
