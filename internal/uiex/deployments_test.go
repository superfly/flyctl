package uiex

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const deploymentJSON = `{
	"id": 2, "app": "my-app", "status": "failed", "current_step": null, "trigger": "webhook:github",
	"git": {"repository": "acme/shop", "ref": "main", "commit": "2222bbb", "commit_message": "Switch to pnpm", "commit_author": "Ada"},
	"release": {"version": 7, "image": null}, "image": null, "plan_status": null,
	"failure": {"step": "build", "category": "npm_build_error", "title": "npm run build failed"},
	"created_at": "2026-11-04T15:05:52Z", "updated_at": "2026-11-04T15:06:40.123456Z",
	"dashboard_url": "https://fly.io/apps/my-app/deployments/2",
	"source": {"repository": "acme/shop", "branch": null, "auto_deploy": true, "config_path": null, "working_directory": "web"},
	"steps": [{"name": "build", "description": "Build image", "status": "failed", "duration_seconds": 12.5}],
	"errors": [{"step": "build", "message": "exit 1", "stderr": null}],
	"generated_files": [{"path": "Dockerfile", "content": "FROM node"}]
}`

func TestDeploymentRequests(t *testing.T) {
	branch, off := "", false

	tests := []struct {
		name, method, uri, body string
		call                    func(ctx context.Context, c *Client) error
	}{
		{"list", http.MethodGet, "/api/v1/apps/my-app/deployments?limit=20", "", func(ctx context.Context, c *Client) error {
			_, err := c.ListDeployments(ctx, "my-app", 20, 0)
			return err
		}},
		{"list before", http.MethodGet, "/api/v1/apps/my-app/deployments?before=9&limit=5", "", func(ctx context.Context, c *Client) error {
			_, err := c.ListDeployments(ctx, "my-app", 5, 9)
			return err
		}},
		{"show", http.MethodGet, "/api/v1/apps/my-app/deployments/latest", "", func(ctx context.Context, c *Client) error {
			_, err := c.GetDeployment(ctx, "my-app", LatestDeployment, 0)
			return err
		}},
		{"show and wait, capped", http.MethodGet, "/api/v1/apps/my-app/deployments/2?wait=30", "", func(ctx context.Context, c *Client) error {
			_, err := c.GetDeployment(ctx, "my-app", "2", time.Hour)
			return err
		}},
		{"logs", http.MethodGet, "/api/v1/apps/my-app/deployments/2/logs", "", func(ctx context.Context, c *Client) error {
			_, err := c.GetDeploymentLogs(ctx, "my-app", "2", DeploymentLogsQuery{})
			return err
		}},
		{"logs of a step", http.MethodGet, "/api/v1/apps/my-app/deployments/2/logs?limit=50&step=build", "", func(ctx context.Context, c *Client) error {
			_, err := c.GetDeploymentLogs(ctx, "my-app", "2", DeploymentLogsQuery{Step: "build", Limit: 50})
			return err
		}},
		{"diagnosis without log lines", http.MethodGet, "/api/v1/apps/my-app/deployments/2/diagnosis?lines=0", "", func(ctx context.Context, c *Client) error {
			_, err := c.GetDeploymentDiagnosis(ctx, "my-app", "2", 0)
			return err
		}},
		{"create", http.MethodPost, "/api/v1/apps/my-app/deployments", `{}`, func(ctx context.Context, c *Client) error {
			_, err := c.CreateDeployment(ctx, "my-app", CreateDeploymentRequest{})
			return err
		}},
		{"create at a ref", http.MethodPost, "/api/v1/apps/my-app/deployments", `{"ref":"dev","replace":true}`, func(ctx context.Context, c *Client) error {
			_, err := c.CreateDeployment(ctx, "my-app", CreateDeploymentRequest{Ref: "dev", Replace: true})
			return err
		}},
		{"retry", http.MethodPost, "/api/v1/apps/my-app/deployments/2/retry", "", func(ctx context.Context, c *Client) error {
			_, err := c.RetryDeployment(ctx, "my-app", "2")
			return err
		}},
		{"cancel", http.MethodPost, "/api/v1/apps/my-app/deployments/2/cancel", "", func(ctx context.Context, c *Client) error {
			_, err := c.CancelDeployment(ctx, "my-app", "2")
			return err
		}},
		{"source", http.MethodGet, "/api/v1/apps/my-app/deployments/source", "", func(ctx context.Context, c *Client) error {
			_, err := c.GetDeploymentSource(ctx, "my-app")
			return err
		}},
		{"source update sends zero values", http.MethodPatch, "/api/v1/apps/my-app/deployments/source", `{"branch":"","auto_deploy":false}`, func(ctx context.Context, c *Client) error {
			_, err := c.UpdateDeploymentSource(ctx, "my-app", UpdateDeploymentSourceRequest{Branch: &branch, AutoDeploy: &off})
			return err
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, client := newBillingTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				assert.Equal(t, tt.method, r.Method)
				assert.Equal(t, tt.uri, r.URL.RequestURI())
				assert.Equal(t, "Bearer fo1_test", r.Header.Get("Authorization"))
				assert.Equal(t, "application/json", r.Header.Get("Accept"))
				if tt.body == "" {
					assert.Empty(t, body)
				} else {
					assert.JSONEq(t, tt.body, string(body))
					assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
				}
				w.Write([]byte(`{}`))
			})
			require.NoError(t, tt.call(ctx, client))
		})
	}
}

func TestGetDeploymentKeepsEveryField(t *testing.T) {
	ctx, client := newBillingTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"data":` + deploymentJSON + `}`))
	})

	deployment, err := client.GetDeployment(ctx, "my-app", "2", 0)
	require.NoError(t, err)
	assert.Equal(t, int64(2), deployment.ID)
	assert.Equal(t, "npm run build failed", deployment.Failure.Title)
	assert.Nil(t, deployment.Source.Branch)

	// The commands print this struct as their --json output.
	out, err := json.Marshal(deployment)
	require.NoError(t, err)
	assert.JSONEq(t, deploymentJSON, string(out))
}

func TestListDeploymentsPage(t *testing.T) {
	ctx, client := newBillingTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"data":[{"id":9,"git":{"ref":"main"}},{"id":8}],"page":{"next_before":8}}`))
	})

	page, err := client.ListDeployments(ctx, "my-app", 2, 0)
	require.NoError(t, err)
	require.Len(t, page.Deployments, 2)
	assert.Equal(t, "main", *page.Deployments[0].Git.Ref)
	assert.Equal(t, int64(8), *page.NextBefore)
}

func TestGetDeploymentDiagnosisIsMarkdown(t *testing.T) {
	ctx, client := newBillingTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Write([]byte("# Fly.io deployment 2"))
	})

	brief, err := client.GetDeploymentDiagnosis(ctx, "my-app", "2", 80)
	require.NoError(t, err)
	assert.Equal(t, "# Fly.io deployment 2", brief)
}

func TestDeploymentsErrors(t *testing.T) {
	tests := []struct {
		name, body, retryAfter string
		status                 int
		want                   DeploymentsError
	}{
		{"message", `{"error":"Deployment 2 is still running."}`, "", 409, DeploymentsError{409, "Deployment 2 is still running.", 0}},
		{"not found", `{"errors":{"detail":"not found"}}`, "", 404, DeploymentsError{404, "not found", 0}},
		{"rate limit", `{"error":"Too many requests"}`, "30", 429, DeploymentsError{429, "Too many requests", 30 * time.Second}},
		{"no JSON", "upstream down\n", "", 504, DeploymentsError{504, "Fly.io answered 504: upstream down", 0}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, client := newBillingTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				if tt.retryAfter != "" {
					w.Header().Set("Retry-After", tt.retryAfter)
				}
				w.WriteHeader(tt.status)
				w.Write([]byte(tt.body))
			})

			_, err := client.GetDeployment(ctx, "my-app", "2", 0)
			var apiErr *DeploymentsError
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, tt.want, *apiErr)
		})
	}
}

func TestDeploymentWritesArentRetried(t *testing.T) {
	requests := 0
	ctx, client := newBillingTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.WriteHeader(http.StatusServiceUnavailable)
	})

	_, err := client.CreateDeployment(ctx, "my-app", CreateDeploymentRequest{})
	require.Error(t, err)
	assert.Equal(t, 1, requests)
}
