package uiex

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flyerr"
)

// PreviewSettings are an app's pull request preview settings, which belong to
// the GitHub repository connected to the app.
type PreviewSettings struct {
	Enabled bool `json:"enabled"`
	// Repository is "owner/name", or nil when the app has no connected repository.
	Repository *string `json:"repository"`
	// PublicRepository is what GitHub says now, nil without a repository.
	PublicRepository *bool `json:"public_repository"`
	AllowForks       bool  `json:"allow_forks"`
	// PublicURLs opens preview URLs to anyone with the link.
	PublicURLs bool `json:"public_urls"`
	// MaxRunning is how many previews run at once; DefaultMaxRunning is the
	// limit when the app sets none.
	MaxRunning        int `json:"max_running"`
	DefaultMaxRunning int `json:"default_max_running"`
	// Trigger says which pull requests start a preview: PreviewTriggerAll, or
	// PreviewTriggerLabel for only those carrying Label.
	Trigger string `json:"trigger"`
	// Label is the label a pull request needs when Trigger is
	// PreviewTriggerLabel, matched case-insensitively. It may be kept while
	// Trigger is PreviewTriggerAll.
	Label *string `json:"label"`
}

// The values of PreviewSettings.Trigger.
const (
	PreviewTriggerAll   = "all"
	PreviewTriggerLabel = "label"
)

// PreviewSettingsUpdate changes the settings it names and keeps the others.
type PreviewSettingsUpdate struct {
	Enabled    *bool
	PublicURLs *bool
	// MaxRunning sets the limit. DefaultMaxRunning goes back to the default
	// and wins over MaxRunning.
	MaxRunning        *int
	DefaultMaxRunning bool
	// Trigger is PreviewTriggerAll or PreviewTriggerLabel. PreviewTriggerLabel
	// needs a label, given in Label or already set.
	Trigger *string
	// Label sets the label. ClearLabel removes it and wins over Label.
	Label      *string
	ClearLabel bool
}

func (u PreviewSettingsUpdate) MarshalJSON() ([]byte, error) {
	body := map[string]any{}
	if u.Enabled != nil {
		body["enabled"] = *u.Enabled
	}
	if u.PublicURLs != nil {
		body["public_urls"] = *u.PublicURLs
	}
	switch {
	case u.DefaultMaxRunning:
		body["max_running"] = nil
	case u.MaxRunning != nil:
		body["max_running"] = *u.MaxRunning
	}
	if u.Trigger != nil {
		body["trigger"] = *u.Trigger
	}
	switch {
	case u.ClearLabel:
		body["label"] = nil
	case u.Label != nil:
		body["label"] = *u.Label
	}

	return json.Marshal(body)
}

// PreviewError is a refusal from the previews API, with its message for the user.
type PreviewError struct {
	StatusCode int
	Message    string
}

func (e *PreviewError) Error() string {
	return e.Message
}

// GetPreviewSettings returns the app's pull request preview settings.
func (c *Client) GetPreviewSettings(ctx context.Context, appName string) (*PreviewSettings, error) {
	var out PreviewSettings
	if err := c.previewDo(ctx, http.MethodGet, appName, "/settings", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdatePreviewSettings changes the app's pull request preview settings and
// returns them all.
func (c *Client) UpdatePreviewSettings(ctx context.Context, appName string, update PreviewSettingsUpdate) (*PreviewSettings, error) {
	var out PreviewSettings
	if err := c.previewDo(ctx, http.MethodPatch, appName, "/settings", update, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// PreviewTime is a timestamp from the previews API, which sends some as
// naive UTC ("2026-12-16T16:26:44") rather than RFC 3339.
type PreviewTime struct{ time.Time }

func (t *PreviewTime) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		*t = PreviewTime{}
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	if parsed, err := time.Parse(time.RFC3339Nano, s); err == nil {
		t.Time = parsed
		return nil
	}
	parsed, err := time.ParseInLocation("2006-01-02T15:04:05.999999999", s, time.UTC)
	if err != nil {
		return fmt.Errorf("previews API sent an unexpected time %q: %w", s, err)
	}
	t.Time = parsed

	return nil
}

// PreviewURL is one URL of a preview: a service of one of its Sprites.
type PreviewURL struct {
	Service string `json:"service"`
	URL     string `json:"url"`
	Role    string `json:"role"`
	Replica int    `json:"replica"`
}

// PreviewBuildStep is a step of a preview or baseline build.
type PreviewBuildStep struct {
	Name        string   `json:"name"`
	Description *string  `json:"description"`
	Status      string   `json:"status"`
	Errors      []string `json:"errors"`
	// Output is the tail of the step's output on a preview, and all of
	// what previews keep in a build log.
	Output string `json:"output"`
}

// PreviewBuild is a build of a preview or of the repository's baseline.
type PreviewBuild struct {
	ID           int64              `json:"id"`
	State        string             `json:"state"`
	Target       string             `json:"target"`
	GitRef       *string            `json:"git_ref"`
	Error        *string            `json:"error"`
	DashboardURL string             `json:"dashboard_url"`
	CreatedAt    PreviewTime        `json:"created_at"`
	Steps        []PreviewBuildStep `json:"steps"`
}

// Preview is an open pull request preview.
type Preview struct {
	PRNumber         int           `json:"pr_number"`
	State            string        `json:"state"`
	HeadSHA          *string       `json:"head_sha"`
	HeadRef          *string       `json:"head_ref"`
	FromFork         bool          `json:"from_fork"`
	AwaitingApproval bool          `json:"awaiting_approval"`
	InProgress       bool          `json:"in_progress"`
	WaitingForSlot   bool          `json:"waiting_for_slot"`
	URLs             []PreviewURL  `json:"urls"`
	LatestBuildID    *int64        `json:"latest_build_id"`
	DashboardURL     string        `json:"dashboard_url"`
	UpdatedAt        PreviewTime   `json:"updated_at"`
	Build            *PreviewBuild `json:"build,omitempty"`
}

// PreviewPullRequest is an open pull request previews can build.
type PreviewPullRequest struct {
	Number  int     `json:"number"`
	Title   string  `json:"title"`
	HeadRef string  `json:"head_ref"`
	HeadSHA string  `json:"head_sha"`
	Author  *string `json:"author"`
	// PreviewState is its open preview's state, nil without one.
	PreviewState *string `json:"preview_state"`
}

// PreviewBaseline is the baseline previews build on, and the baseline build
// running now.
type PreviewBaseline struct {
	Baseline *struct {
		ID         int64       `json:"id"`
		GitSHA     string      `json:"git_sha"`
		ConfigHash string      `json:"config_hash"`
		BuildID    *int64      `json:"build_id"`
		CreatedAt  PreviewTime `json:"created_at"`
	} `json:"baseline"`
	Building *struct {
		ID           int64       `json:"id"`
		State        string      `json:"state"`
		GitRef       *string     `json:"git_ref"`
		DashboardURL string      `json:"dashboard_url"`
		CreatedAt    PreviewTime `json:"created_at"`
	} `json:"building"`
}

// PreviewConfigCheckRequest names what to check: exactly one of a pull
// request's head, a branch, tag or commit, or the file's contents.
type PreviewConfigCheckRequest struct {
	PullRequest int    `json:"pull_request,omitempty"`
	Ref         string `json:"ref,omitempty"`
	Config      string `json:"config,omitempty"`
}

// PreviewConfigCheck is the outcome of validating .fly/preview.yml.
type PreviewConfigCheck struct {
	Valid  bool    `json:"valid"`
	Ref    *string `json:"ref"`
	SHA    *string `json:"sha"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
	Configuration *struct {
		SetupCommand      *string  `json:"setup_command"`
		BuildCommand      *string  `json:"build_command"`
		BaselineCommand   *string  `json:"baseline_command"`
		CheckpointCommand *string  `json:"checkpoint_command"`
		HealthPath        string   `json:"health_path"`
		WorkingDirectory  string   `json:"working_directory"`
		Image             *string  `json:"image"`
		KeepaliveSeconds  *int     `json:"keepalive_seconds"`
		WakePage          bool     `json:"wake_page"`
		HashedFiles       []string `json:"hashed_files"`
		Services          []struct {
			Name string `json:"name"`
			// Command is a shell string or an argv list.
			Command  any      `json:"command"`
			Port     *int     `json:"port"`
			Protocol *string  `json:"protocol"`
			Needs    []string `json:"needs"`
			Public   *bool    `json:"public"`
		} `json:"services"`
	} `json:"configuration"`
	Notes []string `json:"notes"`
}

// ListPreviews returns the app's open previews, newest pull request first.
func (c *Client) ListPreviews(ctx context.Context, appName string) ([]Preview, error) {
	var out []Preview
	if err := c.previewDo(ctx, http.MethodGet, appName, "", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetPreview returns a preview with its latest build. With wait > 0 (up to
// 60 seconds), a preview still building answers once it settles or after
// wait seconds.
func (c *Client) GetPreview(ctx context.Context, appName string, pr int, wait int) (*Preview, error) {
	path := fmt.Sprintf("/%d", pr)
	if wait > 0 {
		path += fmt.Sprintf("?wait=%d", wait)
	}
	return c.previewOne(ctx, http.MethodGet, appName, path, nil)
}

// RebuildPreview builds a preview again at its pull request's latest commit,
// first rebuilding the baseline when freshBaseline is set.
func (c *Client) RebuildPreview(ctx context.Context, appName string, pr int, freshBaseline bool) (*Preview, error) {
	var body any
	if freshBaseline {
		body = map[string]bool{"fresh_baseline": true}
	}
	return c.previewOne(ctx, http.MethodPost, appName, fmt.Sprintf("/%d/rebuild", pr), body)
}

// ApprovePreview approves the pull request's current commit, sha, for building.
func (c *Client) ApprovePreview(ctx context.Context, appName string, pr int, sha string) (*Preview, error) {
	return c.previewOne(ctx, http.MethodPost, appName, fmt.Sprintf("/%d/approve", pr), map[string]string{"sha": sha})
}

// BuildPreview builds a preview for an open pull request, creating it or
// rebuilding it at the latest commit.
func (c *Client) BuildPreview(ctx context.Context, appName string, pr int) (*Preview, error) {
	return c.previewOne(ctx, http.MethodPost, appName, fmt.Sprintf("/%d/build", pr), nil)
}

// RemovePreview deletes a preview's Sprites.
func (c *Client) RemovePreview(ctx context.Context, appName string, pr int) error {
	return c.previewDo(ctx, http.MethodDelete, appName, fmt.Sprintf("/%d", pr), nil, nil)
}

// RemoveAllPreviews removes every open preview of the app and returns how many.
func (c *Client) RemoveAllPreviews(ctx context.Context, appName string) (int, error) {
	var out struct {
		Removed int `json:"removed"`
	}
	path := "?confirm=" + url.QueryEscape(appName)
	if err := c.previewRaw(ctx, http.MethodDelete, appName, path, nil, &out); err != nil {
		return 0, err
	}

	return out.Removed, nil
}

// ListPreviewPullRequests returns the open pull requests previews can build.
func (c *Client) ListPreviewPullRequests(ctx context.Context, appName string) ([]PreviewPullRequest, error) {
	var out []PreviewPullRequest
	if err := c.previewDo(ctx, http.MethodGet, appName, "/pull-requests", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetPreviewBuild returns a preview or baseline build with each step's full
// output.
func (c *Client) GetPreviewBuild(ctx context.Context, appName string, id int64) (*PreviewBuild, error) {
	var out PreviewBuild
	if err := c.previewDo(ctx, http.MethodGet, appName, fmt.Sprintf("/builds/%d", id), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetPreviewBaseline returns the baseline previews build on.
func (c *Client) GetPreviewBaseline(ctx context.Context, appName string) (*PreviewBaseline, error) {
	var out PreviewBaseline
	if err := c.previewDo(ctx, http.MethodGet, appName, "/baseline", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RebuildPreviewBaseline rebuilds the baseline at the default branch's head.
func (c *Client) RebuildPreviewBaseline(ctx context.Context, appName string) (*PreviewBuild, error) {
	var out PreviewBuild
	if err := c.previewDo(ctx, http.MethodPost, appName, "/baseline/rebuild", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CleanUpPreviews queues the repository's preview cleanup now.
func (c *Client) CleanUpPreviews(ctx context.Context, appName string) error {
	return c.previewDo(ctx, http.MethodPost, appName, "/cleanup", nil, nil)
}

// CheckPreviewConfig validates .fly/preview.yml without building anything.
func (c *Client) CheckPreviewConfig(ctx context.Context, appName string, in PreviewConfigCheckRequest) (*PreviewConfigCheck, error) {
	var out PreviewConfigCheck
	if err := c.previewRaw(ctx, http.MethodPost, appName, "/config-check", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) previewOne(ctx context.Context, method, appName, path string, body any) (*Preview, error) {
	var out Preview
	if err := c.previewDo(ctx, method, appName, path, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// previewDo sends a request under the app's previews and decodes the
// response's "data" into out, when out isn't nil.
func (c *Client) previewDo(ctx context.Context, method, appName, path string, body, out any) error {
	if out == nil {
		return c.previewRaw(ctx, method, appName, path, body, nil)
	}
	envelope := struct {
		Data any `json:"data"`
	}{Data: out}

	return c.previewRaw(ctx, method, appName, path, body, &envelope)
}

// previewRaw is previewDo without the "data" envelope: it decodes the whole
// response into out.
func (c *Client) previewRaw(ctx context.Context, method, appName, path string, body, out any) error {
	cfg := config.FromContext(ctx)
	endpoint := fmt.Sprintf("%s/api/v1/apps/%s/deployments/previews%s", c.baseUrl, url.PathEscape(appName), path)

	var reader io.Reader
	if body != nil {
		var buf bytes.Buffer
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return fmt.Errorf("failed to encode request body: %w", err)
		}
		reader = &buf
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Add("Authorization", "Bearer "+cfg.Tokens.GraphQL())
	req.Header.Add("Content-Type", "application/json")

	res, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()

	data, err := io.ReadAll(res.Body)
	if err != nil {
		return fmt.Errorf("failed to read response body: %w", err)
	}

	if res.StatusCode < 200 || res.StatusCode > 299 {
		return previewError(appName, res.StatusCode, data)
	}

	if out == nil || len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("failed to decode response: %w", err)
	}

	return nil
}

func previewError(appName string, status int, body []byte) error {
	var refusal struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &refusal)

	message := refusal.Error
	switch {
	case status == http.StatusNotFound && message == "":
		message = fmt.Sprintf("not found: app %s, or what you asked for, doesn't exist, or pull request previews aren't available for its organization", appName)
	case message == "":
		message = fmt.Sprintf("previews API answered with status %d: %s", status, string(body))
	}

	err := error(&PreviewError{StatusCode: status, Message: message})
	if status < 500 {
		err = flyerr.Expected(err)
	}

	return err
}
