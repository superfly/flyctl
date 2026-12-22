package uiex

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/flyerr"
)

const previewSettingsJSON = `{"data":{"enabled":true,"repository":"acme/web","public_repository":false,
	"allow_forks":false,"public_urls":true,"max_running":10,"default_max_running":5,
	"trigger":"label","label":"preview"}}`

func TestGetPreviewSettings(t *testing.T) {
	ctx, client := newLaunchChecksTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/apps/my-app/deployments/previews/settings", r.URL.Path)
		_, _ = w.Write([]byte(previewSettingsJSON))
	})

	settings, err := client.GetPreviewSettings(ctx, "my-app")
	require.NoError(t, err)
	assert.Equal(t, "acme/web", *settings.Repository)
	assert.False(t, *settings.PublicRepository)
	assert.True(t, settings.Enabled)
	assert.True(t, settings.PublicURLs)
	assert.Equal(t, 10, settings.MaxRunning)
	assert.Equal(t, 5, settings.DefaultMaxRunning)
	assert.Equal(t, PreviewTriggerLabel, settings.Trigger)
	assert.Equal(t, "preview", *settings.Label)
}

func TestUpdatePreviewSettingsSendsOnlyWhatChanges(t *testing.T) {
	yes, three, label, all, name := true, 3, PreviewTriggerLabel, PreviewTriggerAll, "preview"

	for _, tc := range []struct {
		name   string
		update PreviewSettingsUpdate
		body   string
	}{
		{"enable", PreviewSettingsUpdate{Enabled: &yes}, `{"enabled":true}`},
		{"public URLs and a limit", PreviewSettingsUpdate{PublicURLs: &yes, MaxRunning: &three}, `{"public_urls":true,"max_running":3}`},
		{"default limit", PreviewSettingsUpdate{DefaultMaxRunning: true, MaxRunning: &three}, `{"max_running":null}`},
		{"label trigger", PreviewSettingsUpdate{Trigger: &label, Label: &name}, `{"trigger":"label","label":"preview"}`},
		{"every pull request", PreviewSettingsUpdate{Trigger: &all}, `{"trigger":"all"}`},
		{"label only", PreviewSettingsUpdate{Label: &name}, `{"label":"preview"}`},
		{"clear label", PreviewSettingsUpdate{ClearLabel: true, Label: &name}, `{"label":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, client := newLaunchChecksTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPatch, r.Method)
				assert.Equal(t, "/api/v1/apps/my-app/deployments/previews/settings", r.URL.Path)
				body, _ := io.ReadAll(r.Body)
				assert.JSONEq(t, tc.body, string(body))
				_, _ = w.Write([]byte(previewSettingsJSON))
			})

			_, err := client.UpdatePreviewSettings(ctx, "my-app", tc.update)
			require.NoError(t, err)
		})
	}
}

func TestPreviewSettingsErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		message  string
		expected bool
	}{
		{"refusal", http.StatusConflict, `{"error":"my-app has no connected repository"}`, "my-app has no connected repository", true},
		{"not found", http.StatusNotFound, `{"errors":{"detail":"Not Found"}}`, "not found: app my-app, or what you asked for, doesn't exist, or pull request previews aren't available for its organization", true},
		{"server error", http.StatusInternalServerError, `oops`, "previews API answered with status 500: oops", false},
		{"unavailable with a message", http.StatusServiceUnavailable, `{"error":"Try again."}`, "Try again.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, client := newLaunchChecksTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})

			_, err := client.GetPreviewSettings(ctx, "my-app")
			require.EqualError(t, err, tc.message)
			assert.Equal(t, tc.expected, flyerr.IsExpected(err))
		})
	}
}

func TestPreviewRequests(t *testing.T) {
	type call struct{ method, path, body string }

	for _, tc := range []struct {
		name     string
		do       func(*Client) error
		want     call
		response string
	}{
		{"list", func(c *Client) error { _, err := c.ListPreviews(testCtx, "my-app"); return err },
			call{"GET", "/api/v1/apps/my-app/deployments/previews", ""}, `{"data":[]}`},
		{"show waiting", func(c *Client) error { _, err := c.GetPreview(testCtx, "my-app", 4, 30); return err },
			call{"GET", "/api/v1/apps/my-app/deployments/previews/4?wait=30", ""}, `{"data":{"pr_number":4}}`},
		{"rebuild", func(c *Client) error { _, err := c.RebuildPreview(testCtx, "my-app", 4, false); return err },
			call{"POST", "/api/v1/apps/my-app/deployments/previews/4/rebuild", ""}, `{"data":{"pr_number":4}}`},
		{"rebuild fresh", func(c *Client) error { _, err := c.RebuildPreview(testCtx, "my-app", 4, true); return err },
			call{"POST", "/api/v1/apps/my-app/deployments/previews/4/rebuild", `{"fresh_baseline":true}`}, `{"data":{"pr_number":4}}`},
		{"approve", func(c *Client) error { _, err := c.ApprovePreview(testCtx, "my-app", 4, "abc"); return err },
			call{"POST", "/api/v1/apps/my-app/deployments/previews/4/approve", `{"sha":"abc"}`}, `{"data":{"pr_number":4}}`},
		{"build", func(c *Client) error { _, err := c.BuildPreview(testCtx, "my-app", 7); return err },
			call{"POST", "/api/v1/apps/my-app/deployments/previews/7/build", ""}, `{"data":{"pr_number":7}}`},
		{"remove", func(c *Client) error { return c.RemovePreview(testCtx, "my-app", 4) },
			call{"DELETE", "/api/v1/apps/my-app/deployments/previews/4", ""}, ``},
		{"remove all", func(c *Client) error {
			n, err := c.RemoveAllPreviews(testCtx, "my-app")
			assert.Equal(t, 2, n)
			return err
		}, call{"DELETE", "/api/v1/apps/my-app/deployments/previews?confirm=my-app", ""}, `{"removed":2}`},
		{"pull requests", func(c *Client) error { _, err := c.ListPreviewPullRequests(testCtx, "my-app"); return err },
			call{"GET", "/api/v1/apps/my-app/deployments/previews/pull-requests", ""}, `{"data":[]}`},
		{"build log", func(c *Client) error {
			b, err := c.GetPreviewBuild(testCtx, "my-app", 12)
			assert.Equal(t, "boom", b.Steps[0].Output)
			return err
		}, call{"GET", "/api/v1/apps/my-app/deployments/previews/builds/12", ""}, `{"data":{"id":12,"steps":[{"name":"build","output":"boom"}]}}`},
		{"baseline", func(c *Client) error {
			b, err := c.GetPreviewBaseline(testCtx, "my-app")
			assert.Equal(t, int64(9), *b.Baseline.BuildID)
			return err
		}, call{"GET", "/api/v1/apps/my-app/deployments/previews/baseline", ""}, `{"data":{"baseline":{"id":1,"build_id":9},"building":null}}`},
		{"rebuild baseline", func(c *Client) error { _, err := c.RebuildPreviewBaseline(testCtx, "my-app"); return err },
			call{"POST", "/api/v1/apps/my-app/deployments/previews/baseline/rebuild", ""}, `{"data":{"id":13}}`},
		{"cleanup", func(c *Client) error { return c.CleanUpPreviews(testCtx, "my-app") },
			call{"POST", "/api/v1/apps/my-app/deployments/previews/cleanup", ""}, `{"queued":true}`},
		{"config check", func(c *Client) error {
			check, err := c.CheckPreviewConfig(testCtx, "my-app", PreviewConfigCheckRequest{PullRequest: 4})
			assert.False(t, check.Valid)
			assert.Equal(t, "services is required", check.Errors[0].Message)
			return err
		}, call{"POST", "/api/v1/apps/my-app/deployments/previews/config-check", `{"pull_request":4}`},
			`{"valid":false,"errors":[{"message":"services is required"}],"configuration":null,"notes":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got call
			ctx, client := newLaunchChecksTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				got = call{r.Method, r.URL.RequestURI(), strings.TrimSpace(string(body))}
				_, _ = w.Write([]byte(tc.response))
			})
			testCtx = ctx

			require.NoError(t, tc.do(client))
			assert.Equal(t, tc.want, got)
		})
	}
}

// testCtx is the context of TestPreviewRequests' current case.
var testCtx context.Context

func TestPreviewTimeReadsNaiveAndZonedTimes(t *testing.T) {
	var got struct {
		Naive, Fraction, Zoned, Null PreviewTime
	}
	require.NoError(t, json.Unmarshal([]byte(`{"Naive":"2026-12-16T16:26:44","Fraction":"2026-12-16T16:26:44.123456","Zoned":"2026-12-16T13:26:44-03:00","Null":null}`), &got))

	want := time.Date(2026, 12, 16, 16, 26, 44, 0, time.UTC)
	assert.True(t, got.Naive.Equal(want))
	assert.True(t, got.Fraction.Equal(want.Add(123456*time.Microsecond)))
	assert.True(t, got.Zoned.Equal(want))
	assert.True(t, got.Null.IsZero())

	var bad PreviewTime
	assert.Error(t, json.Unmarshal([]byte(`"yesterday"`), &bad))
}
