package flypages

import (
	"encoding/json"
	"fmt"
	"strconv"
)

// Site is a static site, as /v1/sites returns it.
type Site struct {
	ID                  string     `json:"id"`
	Name                string     `json:"name"`
	Subdomain           string     `json:"subdomain"`
	Owner               string     `json:"owner,omitempty"`
	OwnerSlug           string     `json:"owner_slug,omitempty"`
	DefaultURL          string     `json:"default_url"`
	SPA                 bool       `json:"spa"`
	Suspended           bool       `json:"suspended"`
	SuspendReason       string     `json:"suspend_reason,omitempty"`
	Visibility          string     `json:"visibility,omitempty"`
	CurrentDeploymentID string     `json:"current_deployment_id,omitempty"`
	HTMLCache           *HTMLCache `json:"html_cache,omitempty"`
	IPRate              *IPRate    `json:"ip_rate,omitempty"`
	RulesMode           string     `json:"rules_mode,omitempty"`
	RuleSamples         bool       `json:"rule_samples"`
	Backends            []Backend  `json:"backends,omitempty"`
	Domains             []Domain   `json:"domains,omitempty"`
	// AccessToken and AccessURL come only from SetVisibility("private").
	AccessToken string `json:"access_token,omitempty"`
	AccessURL   string `json:"access_url,omitempty"`
}

// Status is "suspended" or "live".
func (s Site) Status() string {
	if s.Suspended {
		return "suspended"
	}

	return "live"
}

// HTMLCache is how browsers cache a site's HTML.
type HTMLCache struct {
	Mode      string   `json:"mode"`
	MaxAge    int64    `json:"max_age"`
	SWR       int64    `json:"stale_while_revalidate"`
	Applied   bool     `json:"applied"`
	Overrides []string `json:"overrides"`
}

func (h *HTMLCache) String() string {
	var out string
	if h.Mode == "swr" {
		out = fmt.Sprintf("swr (max-age=%d, stale-while-revalidate=%d)", h.MaxAge, h.SWR)
		if !h.Applied {
			out += ", not applied: the site is private"
		}
	} else {
		out = "revalidate (max-age=0, must-revalidate)"
	}
	if len(h.Overrides) == 0 {
		out += ", platform default"
	}

	return out
}

// IPRate is a site's per-client-IP request limit.
type IPRate struct {
	ReqPerSec float64 `json:"req_per_sec"`
	Burst     int64   `json:"burst"`
	Source    string  `json:"source"` // plan | site | off
}

func (r *IPRate) String() string {
	if r.Source == "off" || r.ReqPerSec <= 0 {
		return "off"
	}
	s := fmt.Sprintf("%s/s per client IP, burst %d", strconv.FormatFloat(r.ReqPerSec, 'f', -1, 64), r.Burst)
	if r.Source == "plan" {
		s += ", plan default"
	}

	return s
}

// Deployment is one retained deploy of a site.
type Deployment struct {
	ID           string          `json:"id"`
	SiteID       string          `json:"site_id,omitempty"`
	ContentHash  string          `json:"content_hash,omitempty"`
	FileCount    int             `json:"file_count"`
	RulesCount   int             `json:"rules_count"`
	Status       string          `json:"status"`
	PreviewURL   string          `json:"preview_url,omitempty"`
	ConfigReport json.RawMessage `json:"config_report,omitempty"`
}

// SiteDetail is a site with its deployments, newest first.
type SiteDetail struct {
	Site        Site         `json:"site"`
	Deployments []Deployment `json:"deployments"`
}

// PreviousDeployment is the newest deployment that isn't live, or "".
func (d *SiteDetail) PreviousDeployment() string {
	for _, dep := range d.Deployments {
		if dep.ID != d.Site.CurrentDeploymentID {
			return dep.ID
		}
	}

	return ""
}

// RollbackResult is the deployment a rollback made live.
type RollbackResult struct {
	Deployment Deployment `json:"deployment"`
	URL        string     `json:"url"`
}

// DNSRecord is a record to set for a custom domain.
type DNSRecord struct {
	Type    string `json:"type"`
	Name    string `json:"name"`
	Value   string `json:"value"`
	Purpose string `json:"purpose,omitempty"`
}

// Domain is a site's custom domain.
type Domain struct {
	ID         string      `json:"id"`
	Hostname   string      `json:"hostname"`
	CertStatus string      `json:"cert_status"`
	DNSRecords []DNSRecord `json:"dns_records"`
}

// Backend is a site's same-origin backend, mounted at Prefix.
type Backend struct {
	ID           string   `json:"id,omitempty"`
	Prefix       string   `json:"prefix"`
	Upstream     string   `json:"upstream"`
	Mode         string   `json:"mode,omitempty"`
	Private      bool     `json:"private"`
	App          string   `json:"app,omitempty"`
	Sprite       string   `json:"sprite,omitempty"`
	Status       string   `json:"status,omitempty"`
	StatusReason string   `json:"status_reason,omitempty"`
	LastError    string   `json:"last_error,omitempty"`
	CheckedAt    string   `json:"checked_at,omitempty"`
	Warnings     []string `json:"warnings,omitempty"`
	Port         int      `json:"port,omitempty"`
	Peers        []Peer   `json:"peers,omitempty"`
	// Secret is returned once, by connect and rotate-secret.
	Secret string `json:"secret,omitempty"`
	Expect *struct {
		FlySrcApp string `json:"fly_src_app"`
		FlySrcOrg string `json:"fly_src_org"`
	} `json:"expect,omitempty"`
}

// ModeName is the backend's mode, "public" when unset.
func (b Backend) ModeName() string {
	if b.Mode == "" {
		return "public"
	}

	return b.Mode
}

// Peer is a WireGuard peer a network backend reaches its app through.
type Peer struct {
	Region string `json:"region"`
	Status string `json:"status"`
}

// Usage is an organization's usage against its plan.
type Usage struct {
	Owner     string `json:"owner"`
	OwnerSlug string `json:"owner_slug"`
	Plan      string `json:"plan"`
	State     string `json:"state"`
	Egress    struct {
		Bytes     int64  `json:"bytes"`
		SoftLimit *int64 `json:"soft_limit"`
		HardLimit *int64 `json:"hard_limit"`
	} `json:"egress"`
	Storage struct {
		Bytes int64  `json:"bytes"`
		Limit *int64 `json:"limit"`
	} `json:"storage"`
	Sites *struct {
		Count int64  `json:"count"`
		Limit *int64 `json:"limit"`
	} `json:"sites"`
	Limits struct {
		MaxFileBytes  *int64 `json:"max_file_bytes"`
		MaxMediaBytes *int64 `json:"max_media_bytes"`
		AllowMedia    bool   `json:"allow_large_media"`
	} `json:"limits"`
	Warnings  []string `json:"warnings"`
	LimitsDoc string   `json:"limits_doc"`
}

// Analytics are a site's server-side request counts.
type Analytics struct {
	WindowDays int `json:"window_days"`
	Totals     struct {
		Requests int64 `json:"requests"`
		Bytes    int64 `json:"bytes"`
	} `json:"totals"`
	Variants map[string]struct {
		Requests int64 `json:"requests"`
		Bytes    int64 `json:"bytes"`
	} `json:"variants"`
	Clients map[string]struct {
		Requests         int64 `json:"requests"`
		Bytes            int64 `json:"bytes"`
		VerifiedRequests int64 `json:"verified_requests"`
	} `json:"clients"`
	Statuses map[string]int64 `json:"statuses"`
	TopPaths []struct {
		Path     string `json:"path"`
		Requests int64  `json:"requests"`
		Bytes    int64  `json:"bytes"`
	} `json:"top_paths"`
}

// ConfigReport is what a deploy's Netlify/Vercel config converted to, and
// every rule that didn't convert.
type ConfigReport struct {
	Sources   []string `json:"sources"`
	Converted struct {
		Redirects int            `json:"redirects"`
		Rewrites  int            `json:"rewrites"`
		Headers   int            `json:"headers"`
		Settings  map[string]any `json:"settings"`
	} `json:"converted"`
	Unsupported []struct {
		File   string `json:"file"`
		Line   int    `json:"line"`
		Rule   string `json:"rule"`
		Reason string `json:"reason"`
	} `json:"unsupported"`
}

// EdgeRule is one edge rule, from a deploy's _rules file or an override.
type EdgeRule struct {
	ID       string   `json:"id"`
	Line     int      `json:"line,omitempty"`
	Source   string   `json:"source,omitempty"`
	Action   string   `json:"action"`
	Path     string   `json:"path,omitempty"`
	Methods  []string `json:"methods,omitempty"`
	Hosts    []string `json:"hosts,omitempty"`
	IPs      []string `json:"ips,omitempty"`
	Mode     string   `json:"mode,omitempty"`
	Clients  []string `json:"clients,omitempty"`
	Verified *bool    `json:"verified,omitempty"`
	Headers  []struct {
		Name  string  `json:"name"`
		Value *string `json:"value,omitempty"`
	} `json:"headers,omitempty"`
	To     string `json:"to,omitempty"`
	Status int    `json:"status,omitempty"`
	Rate   *struct {
		Requests int64 `json:"requests"`
		Period   int64 `json:"period"`
	} `json:"rate,omitempty"`
	Burst     int64  `json:"burst,omitempty"`
	Note      string `json:"note,omitempty"`
	ExpiresAt string `json:"expires_at,omitempty"`
}

// RuleSet is a site's overrides plus the live (or a given) deploy's rules.
type RuleSet struct {
	DeploymentID string     `json:"deployment_id"`
	Overrides    []EdgeRule `json:"overrides"`
	Rules        []EdgeRule `json:"rules"`
}

// RuleError is a problem in a _rules file.
type RuleError struct {
	File   string `json:"file"`
	Line   *int   `json:"line"`
	Reason string `json:"reason"`
}

// RulesCheck is the result of compiling a _rules file.
type RulesCheck struct {
	Valid  bool        `json:"valid"`
	Count  int         `json:"count"`
	Errors []RuleError `json:"errors"`
	Rules  []EdgeRule  `json:"rules"`
}

// ClientClasses are the classes a rule's client= can name, and the crawlers
// whose published IP ranges verify them.
type ClientClasses struct {
	Classes []struct {
		Name        string   `json:"name"`
		Description string   `json:"description"`
		Verifiable  []string `json:"verifiable"`
	} `json:"classes"`
	Verifiers []struct {
		Name      string `json:"name"`
		Class     string `json:"class"`
		Prefixes  int    `json:"prefixes"`
		FetchedAt string `json:"fetched_at"`
		LastError string `json:"last_error"`
	} `json:"verifiers"`
}

// RuleStats counts each rule's matches.
type RuleStats struct {
	WindowDays  int    `json:"window_days"`
	RulesMode   string `json:"rules_mode"`
	RuleSamples bool   `json:"rule_samples"`
	Rules       []struct {
		ID      string `json:"id"`
		Matches int64  `json:"matches"`
		ByMode  map[string]struct {
			Matches  int64            `json:"matches"`
			Outcomes map[string]int64 `json:"outcomes"`
			Clients  map[string]int64 `json:"clients"`
		} `json:"by_mode"`
		Clients map[string]int64 `json:"clients"`
		Last24h map[string]struct {
			Matches  int64            `json:"matches"`
			Outcomes map[string]int64 `json:"outcomes"`
		} `json:"last_24h"`
		Samples []struct {
			At       string `json:"at"`
			Mode     string `json:"mode"`
			Outcome  string `json:"outcome"`
			Path     string `json:"path"`
			Client   string `json:"client_class"`
			IPPrefix string `json:"ip_prefix"`
		} `json:"samples"`
	} `json:"rules"`
}

// ConfigCheck is what a project's Netlify/Vercel config converts to, plus
// canonical _redirects and _headers files holding every converted rule.
type ConfigCheck struct {
	Report ConfigReport      `json:"report"`
	Files  map[string]string `json:"files"`
}
