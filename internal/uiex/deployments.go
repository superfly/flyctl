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
	"strings"
	"time"

	fly "github.com/superfly/fly-go"

	"github.com/superfly/flyctl/internal/config"
)

// LatestDeployment works anywhere a deployment ID does.
const LatestDeployment = "latest"

// MaxDeploymentWait is the longest GetDeployment can wait for a change.
const MaxDeploymentWait = 30 * time.Second

// DeploymentStatusRunning is the status of a deployment that hasn't finished.
const DeploymentStatusRunning = "running"

// DeploymentStatusComplete is the status of a deployment that succeeded.
const DeploymentStatusComplete = "complete"

// DeploymentPlanAwaitingConfirmation is the plan status of a first launch that
// stays running until someone confirms its plan.
const DeploymentPlanAwaitingConfirmation = "awaiting_confirmation"

// DeploymentsError is an error answer from the deployments API.
type DeploymentsError struct {
	StatusCode int
	// Message is the API's own explanation, written to be shown to the user,
	// except for a 404, which only says "not found": the API answers the same for
	// what doesn't exist and what the token can't access.
	Message    string
	RetryAfter time.Duration
}

func (e *DeploymentsError) Error() string {
	return e.Message
}

type DeploymentGit struct {
	Repository    *string `json:"repository"`
	Ref           *string `json:"ref"`
	Commit        *string `json:"commit"`
	CommitMessage *string `json:"commit_message"`
	CommitAuthor  *string `json:"commit_author"`
}

type DeploymentRelease struct {
	Version int     `json:"version"`
	Image   *string `json:"image"`
}

type DeploymentFailure struct {
	Step     *string `json:"step"`
	Category string  `json:"category"`
	Title    string  `json:"title"`
}

type DeploymentSummary struct {
	ID int64 `json:"id"`
	// App is the app's name.
	App string `json:"app"`
	// Status is running, complete, failed or stopped.
	Status       string             `json:"status"`
	CurrentStep  *string            `json:"current_step"`
	Trigger      *string            `json:"trigger"`
	Git          DeploymentGit      `json:"git"`
	Release      *DeploymentRelease `json:"release"`
	Image        *string            `json:"image"`
	PlanStatus   *string            `json:"plan_status"`
	Failure      *DeploymentFailure `json:"failure"`
	CreatedAt    time.Time          `json:"created_at"`
	UpdatedAt    time.Time          `json:"updated_at"`
	DashboardURL string             `json:"dashboard_url"`
}

type DeploymentStep struct {
	Name            string   `json:"name"`
	Description     string   `json:"description"`
	Status          string   `json:"status"`
	DurationSeconds *float64 `json:"duration_seconds"`
}

type DeploymentStepError struct {
	Step    string  `json:"step"`
	Message string  `json:"message"`
	Stderr  *string `json:"stderr"`
}

type DeploymentFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// DeploymentSource is the app's GitHub repository settings, which decide what
// the next deployment builds.
type DeploymentSource struct {
	Repository string `json:"repository"`
	// Branch is nil for the repository's default branch.
	Branch           *string `json:"branch"`
	AutoDeploy       bool    `json:"auto_deploy"`
	ConfigPath       *string `json:"config_path"`
	WorkingDirectory *string `json:"working_directory"`
}

type Deployment struct {
	DeploymentSummary
	Source         *DeploymentSource     `json:"source"`
	Steps          []DeploymentStep      `json:"steps"`
	Errors         []DeploymentStepError `json:"errors"`
	GeneratedFiles []DeploymentFile      `json:"generated_files"`
}

type DeploymentPage struct {
	Deployments []DeploymentSummary
	// NextBefore is the before value for the next page, or nil on the last one.
	NextBefore *int64
}

type DeploymentLogLine struct {
	Step    string `json:"step"`
	Type    string `json:"type"`
	Message string `json:"message"`
}

type DeploymentLogs struct {
	DeploymentID int64  `json:"deployment_id"`
	Status       string `json:"status"`
	Available    bool   `json:"available"`
	// UnavailableReason is expired or temporarily_unavailable.
	UnavailableReason *string             `json:"unavailable_reason"`
	Truncated         bool                `json:"truncated"`
	Lines             []DeploymentLogLine `json:"lines"`
}

type DeploymentLogsQuery struct {
	Step string
	// Limit keeps the last lines; 0 keeps all the API has.
	Limit int
}

type CreateDeploymentRequest struct {
	// Ref is a branch or a full commit SHA, by default the settings' branch.
	Ref string `json:"ref,omitempty"`
	// Replace stops the running deployment, if there is one.
	Replace bool `json:"replace,omitempty"`
}

// UpdateDeploymentSourceRequest leaves out nil fields. An empty string goes
// back to that setting's default.
type UpdateDeploymentSourceRequest struct {
	Branch           *string `json:"branch,omitempty"`
	AutoDeploy       *bool   `json:"auto_deploy,omitempty"`
	ConfigPath       *string `json:"config_path,omitempty"`
	WorkingDirectory *string `json:"working_directory,omitempty"`
}

// ListDeployments lists the app's deployments, newest first. A non-zero before
// is a deployment ID, and lists only those older than it.
func (c *Client) ListDeployments(ctx context.Context, appName string, limit int, before int64) (*DeploymentPage, error) {
	query := url.Values{"limit": {strconv.Itoa(limit)}}
	if before > 0 {
		query.Set("before", strconv.FormatInt(before, 10))
	}

	var out struct {
		Data []DeploymentSummary `json:"data"`
		Page struct {
			NextBefore *int64 `json:"next_before"`
		} `json:"page"`
	}
	if err := c.deploymentsDo(ctx, http.MethodGet, deploymentsPath(appName), query, nil, &out); err != nil {
		return nil, err
	}

	return &DeploymentPage{Deployments: out.Data, NextBefore: out.Page.NextBefore}, nil
}

// GetDeployment returns a deployment. If it is running, the API waits up to
// wait for it to change before it answers.
func (c *Client) GetDeployment(ctx context.Context, appName, id string, wait time.Duration) (*Deployment, error) {
	query := url.Values{}
	if seconds := int(min(wait, MaxDeploymentWait).Seconds()); seconds > 0 {
		query.Set("wait", strconv.Itoa(seconds))
	}

	return deploymentsData[Deployment](ctx, c, http.MethodGet, deploymentsPath(appName, id), query, nil)
}

func (c *Client) GetDeploymentLogs(ctx context.Context, appName, id string, q DeploymentLogsQuery) (*DeploymentLogs, error) {
	query := url.Values{}
	if q.Step != "" {
		query.Set("step", q.Step)
	}
	if q.Limit > 0 {
		query.Set("limit", strconv.Itoa(q.Limit))
	}

	return deploymentsData[DeploymentLogs](ctx, c, http.MethodGet, deploymentsPath(appName, id, "logs"), query, nil)
}

// GetDeploymentDiagnosis returns a Markdown brief on the deployment, with up to
// lines lines of its log.
func (c *Client) GetDeploymentDiagnosis(ctx context.Context, appName, id string, lines int) (string, error) {
	query := url.Values{"lines": {strconv.Itoa(lines)}}
	body, err := c.deploymentsRequest(ctx, http.MethodGet, deploymentsPath(appName, id, "diagnosis"), query, nil)

	return string(body), err
}

// CreateDeployment deploys the app's GitHub repository.
func (c *Client) CreateDeployment(ctx context.Context, appName string, in CreateDeploymentRequest) (*Deployment, error) {
	return deploymentsData[Deployment](ctx, c, http.MethodPost, deploymentsPath(appName), nil, in)
}

// RetryDeployment starts a new deployment of what a finished one deployed.
func (c *Client) RetryDeployment(ctx context.Context, appName, id string) (*Deployment, error) {
	return deploymentsData[Deployment](ctx, c, http.MethodPost, deploymentsPath(appName, id, "retry"), nil, nil)
}

// CancelDeployment stops a running deployment.
func (c *Client) CancelDeployment(ctx context.Context, appName, id string) (*Deployment, error) {
	return deploymentsData[Deployment](ctx, c, http.MethodPost, deploymentsPath(appName, id, "cancel"), nil, nil)
}

func (c *Client) GetDeploymentSource(ctx context.Context, appName string) (*DeploymentSource, error) {
	return deploymentsData[DeploymentSource](ctx, c, http.MethodGet, deploymentsPath(appName, "source"), nil, nil)
}

func (c *Client) UpdateDeploymentSource(ctx context.Context, appName string, in UpdateDeploymentSourceRequest) (*DeploymentSource, error) {
	return deploymentsData[DeploymentSource](ctx, c, http.MethodPatch, deploymentsPath(appName, "source"), nil, in)
}

func deploymentsPath(appName string, rest ...string) string {
	path := "/api/v1/apps/" + url.PathEscape(appName) + "/deployments"
	for _, segment := range rest {
		path += "/" + url.PathEscape(segment)
	}

	return path
}

func deploymentsData[T any](ctx context.Context, c *Client, method, path string, query url.Values, in any) (*T, error) {
	var out struct {
		Data T `json:"data"`
	}
	if err := c.deploymentsDo(ctx, method, path, query, in, &out); err != nil {
		return nil, err
	}

	return &out.Data, nil
}

func (c *Client) deploymentsDo(ctx context.Context, method, path string, query url.Values, in, out any) error {
	body, err := c.deploymentsRequest(ctx, method, path, query, in)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("failed to decode response, please try again: %w", err)
	}

	return nil
}

func (c *Client) deploymentsRequest(ctx context.Context, method, path string, query url.Values, in any) ([]byte, error) {
	var reqBody io.Reader
	if in != nil {
		var buf bytes.Buffer
		if err := json.NewEncoder(&buf).Encode(in); err != nil {
			return nil, fmt.Errorf("failed to encode request: %w", err)
		}
		reqBody = &buf
	}

	// A write that got no answer may still have started a deployment.
	if method != http.MethodGet {
		ctx = fly.WithoutHTTPRetries(ctx)
	}

	target := c.baseUrl.String() + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+config.FromContext(ctx).Tokens.GraphQL())
	// Also for the Markdown diagnosis: the API refuses any other type.
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	res, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, deploymentsError(res, body)
	}

	return body, nil
}

func deploymentsError(res *http.Response, body []byte) error {
	var out struct {
		Error  string `json:"error"`
		Errors struct {
			Detail string `json:"detail"`
		} `json:"errors"`
	}
	_ = json.Unmarshal(body, &out)

	return &DeploymentsError{
		StatusCode: res.StatusCode,
		Message: cmp.Or(out.Error, out.Errors.Detail,
			fmt.Sprintf("Fly.io answered %d: %s", res.StatusCode, firstLine(body))),
		RetryAfter: retryAfter(res.Header, 0),
	}
}

// firstLine is the start of a body that isn't the API's JSON, such as a proxy's
// error page: enough to say what answered, without printing the page.
func firstLine(body []byte) string {
	const limit = 200

	line, _, _ := bytes.Cut(bytes.TrimSpace(body), []byte("\n"))
	line = bytes.TrimSpace(line)
	if len(line) <= limit {
		return string(line)
	}

	return strings.ToValidUTF8(string(line[:limit]), "") + "…"
}
