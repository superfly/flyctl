// Package prometheus queries Fly.io's managed Prometheus, which serves the
// standard Prometheus HTTP query API for each organization at
// https://api.fly.io/prometheus/<org-slug>/.
package prometheus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/superfly/fly-go/tokens"
)

// DefaultTimeout bounds one query, retries included.
const DefaultTimeout = 60 * time.Second

// Client runs queries against one organization's Prometheus.
type Client struct {
	httpClient *http.Client
	endpoint   string
	org        string
	tokens     *tokens.Tokens
	timeout    time.Duration
}

// New returns a Client for org. baseURL is the API host (https://api.fly.io);
// the client adds /prometheus/<org>/api/v1/...
func New(httpClient *http.Client, baseURL *url.URL, org string, toks *tokens.Tokens) *Client {
	base := strings.TrimSuffix(baseURL.String(), "/")

	return &Client{
		httpClient: httpClient,
		endpoint:   base + "/prometheus/" + url.PathEscape(org) + "/api/v1",
		org:        org,
		tokens:     toks,
		timeout:    DefaultTimeout,
	}
}

// Org returns the organization slug the client queries.
func (c *Client) Org() string { return c.org }

// Response is a Prometheus API response. Data stays raw until Result decodes it,
// so a caller can also print the body unchanged.
type Response struct {
	Status    string          `json:"status"`
	Data      json.RawMessage `json:"data"`
	ErrorType string          `json:"errorType"`
	Error     string          `json:"error"`
	Warnings  []string        `json:"warnings"`
	IsPartial bool            `json:"isPartial"`
}

// Result is the decoded data of a query response.
type Result struct {
	// ResultType is vector, matrix, scalar or string.
	ResultType string `json:"resultType"`
	// Series holds the series of a vector or matrix. A vector's series have
	// one point each.
	Series []Series `json:"-"`
	// Scalar holds the point of a scalar or string result.
	Scalar *Point `json:"-"`
}

// Series is one labelled time series.
type Series struct {
	Labels map[string]string
	Points []Point
}

// Point is a sample. Value is NaN or ±Inf when Prometheus says so.
type Point struct {
	Time  time.Time
	Value float64
	// Raw is the value as Prometheus sent it, for string results.
	Raw string
}

// Decode decodes the response's data.
func (r *Response) Decode() (*Result, error) {
	var raw struct {
		ResultType string          `json:"resultType"`
		Result     json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(r.Data, &raw); err != nil {
		return nil, fmt.Errorf("can't decode Prometheus data: %w", err)
	}
	out := &Result{ResultType: raw.ResultType}

	switch raw.ResultType {
	case "vector":
		var items []struct {
			Metric map[string]string `json:"metric"`
			Value  [2]any            `json:"value"`
		}
		if err := json.Unmarshal(raw.Result, &items); err != nil {
			return nil, fmt.Errorf("can't decode Prometheus vector: %w", err)
		}
		for _, it := range items {
			p, err := decodePoint(it.Value)
			if err != nil {
				return nil, err
			}
			out.Series = append(out.Series, Series{Labels: it.Metric, Points: []Point{p}})
		}
	case "matrix":
		var items []struct {
			Metric map[string]string `json:"metric"`
			Values [][2]any          `json:"values"`
		}
		if err := json.Unmarshal(raw.Result, &items); err != nil {
			return nil, fmt.Errorf("can't decode Prometheus matrix: %w", err)
		}
		for _, it := range items {
			s := Series{Labels: it.Metric}
			for _, v := range it.Values {
				p, err := decodePoint(v)
				if err != nil {
					return nil, err
				}
				s.Points = append(s.Points, p)
			}
			out.Series = append(out.Series, s)
		}
	case "scalar", "string":
		var v [2]any
		if err := json.Unmarshal(raw.Result, &v); err != nil {
			return nil, fmt.Errorf("can't decode Prometheus %s: %w", raw.ResultType, err)
		}
		p, err := decodePoint(v)
		if err != nil && raw.ResultType == "scalar" {
			return nil, err
		}
		out.Scalar = &p
	default:
		return nil, fmt.Errorf("unknown Prometheus result type %q", raw.ResultType)
	}

	return out, nil
}

func decodePoint(v [2]any) (Point, error) {
	ts, ok := v[0].(float64)
	if !ok {
		return Point{}, fmt.Errorf("can't decode Prometheus timestamp %v", v[0])
	}
	sec, frac := math.Modf(ts)
	p := Point{Time: time.Unix(int64(sec), int64(frac*1e9)).UTC()}
	s, ok := v[1].(string)
	if !ok {
		return p, fmt.Errorf("can't decode Prometheus value %v", v[1])
	}
	p.Raw = s
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		p.Value = math.NaN()

		return p, fmt.Errorf("can't decode Prometheus value %q", s)
	}
	p.Value = f

	return p, nil
}

// Query runs an instant query. A zero at evaluates at the server's now.
func (c *Client) Query(ctx context.Context, query string, at time.Time) (*Response, []byte, error) {
	params := url.Values{"query": {query}}
	if !at.IsZero() {
		params.Set("time", formatTime(at))
	}

	return c.do(ctx, "/query", params)
}

// QueryRange runs a range query.
func (c *Client) QueryRange(ctx context.Context, query string, start, end time.Time, step time.Duration) (*Response, []byte, error) {
	params := url.Values{
		"query": {query},
		"start": {formatTime(start)},
		"end":   {formatTime(end)},
		"step":  {strconv.FormatFloat(step.Seconds(), 'f', -1, 64)},
	}

	return c.do(ctx, "/query_range", params)
}

func formatTime(t time.Time) string {
	return strconv.FormatFloat(float64(t.UnixMilli())/1000, 'f', -1, 64)
}

func (c *Client) do(parent context.Context, path string, params url.Values) (*Response, []byte, error) {
	ctx, cancel := context.WithTimeout(parent, c.timeout)
	defer cancel()
	// Only the client's own deadline is a TimeoutError; a caller's deadline
	// or cancellation is returned as it is.
	timedOut := func(err error) bool {
		return errors.Is(err, context.DeadlineExceeded) && parent.Err() == nil && ctx.Err() != nil
	}

	// POST keeps long queries out of the URL; the API takes both.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+path, strings.NewReader(params.Encode()))
	if err != nil {
		return nil, nil, fmt.Errorf("can't build Prometheus request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if c.tokens != nil {
		// The endpoint reads macaroons with the FlyV1 scheme and rejects OAuth
		// tokens, so send the same header as Machines API requests.
		req.Header.Set("Authorization", c.tokens.FlapsHeader())
	}

	res, err := c.httpClient.Do(req)
	if err != nil {
		if timedOut(err) {
			return nil, nil, &TimeoutError{Org: c.org, After: c.timeout}
		}

		return nil, nil, fmt.Errorf("can't reach Prometheus for organization %s: %w", c.org, err)
	}
	defer res.Body.Close()

	body, err := io.ReadAll(res.Body)
	if err != nil {
		if timedOut(err) {
			return nil, nil, &TimeoutError{Org: c.org, After: c.timeout}
		}

		return nil, nil, fmt.Errorf("can't read Prometheus response: %w", err)
	}

	var out Response
	jsonErr := json.Unmarshal(body, &out)

	if res.StatusCode >= 200 && res.StatusCode <= 299 && jsonErr == nil && out.Status == "success" {
		return &out, body, nil
	}

	return nil, body, &APIError{
		Org:        c.org,
		StatusCode: res.StatusCode,
		ErrorType:  out.ErrorType,
		Message:    errorMessage(&out, jsonErr, body),
	}
}

func errorMessage(r *Response, jsonErr error, body []byte) string {
	if jsonErr == nil && r.Error != "" {
		return r.Error
	}
	msg := strings.TrimSpace(string(body))
	if len(msg) > 500 {
		msg = msg[:500] + "…"
	}

	return msg
}

// APIError is an error answer from the Prometheus API or the proxy in front of it.
type APIError struct {
	Org        string
	StatusCode int
	// ErrorType is Prometheus' errorType, when the answer has one.
	ErrorType string
	Message   string
}

func (e *APIError) Error() string {
	switch e.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Sprintf("your token can't read metrics for organization %s (HTTP %d: %s). "+
			"Metrics need a Fly.io macaroon token (fm2_...) for the organization: run `fly auth login` again, "+
			"or set FLY_API_TOKEN to a token from `fly tokens create org` or `fly tokens create readonly`",
			e.Org, e.StatusCode, e.Message)
	case http.StatusNotFound:
		return fmt.Sprintf("Prometheus has no organization %s, or your token can't see it (HTTP 404: %s)", e.Org, e.Message)
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return fmt.Sprintf("Prometheus rejected the query: %s", e.Message)
	case http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return fmt.Sprintf("Prometheus couldn't answer for organization %s (HTTP %d: %s). "+
			"Try again, or ask for less: a shorter range, a larger step or fewer series", e.Org, e.StatusCode, e.Message)
	default:
		return fmt.Sprintf("Prometheus for organization %s answered HTTP %d: %s", e.Org, e.StatusCode, e.Message)
	}
}

// TimeoutError is returned when a query takes longer than the client waits.
type TimeoutError struct {
	Org   string
	After time.Duration
}

func (e *TimeoutError) Error() string {
	return fmt.Sprintf("Prometheus for organization %s didn't answer within %s. "+
		"Ask for less: a shorter range, a larger step or fewer series", e.Org, e.After)
}
