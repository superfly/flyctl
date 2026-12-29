package deployments

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

type result struct {
	stdout, stderr string
	err            error
}

func run(t *testing.T, client *mock.UiexClient, runner command.Runner, path string, args ...string) result {
	t.Helper()

	cmd, _, err := New().Find(strings.Fields(path))
	require.NoError(t, err)
	require.NoError(t, cmd.ParseFlags(args))
	require.NoError(t, cmd.ValidateArgs(cmd.Flags().Args()))

	io, _, out, errOut := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), io)
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: slices.Contains(args, "--json")})
	ctx = uiexutil.NewContextWithClient(ctx, client)
	ctx = appconfig.WithName(ctx, "my-app")
	ctx = flagctx.NewContext(ctx, cmd.Flags())

	err = runner(ctx)

	return result{out.String(), errOut.String(), err}
}

func ptr[T any](v T) *T { return &v }

const sha = "2222bbb2222bbb2222bbb2222bbb2222bbb2222b"

func failed() uiex.Deployment {
	return uiex.Deployment{
		DeploymentSummary: uiex.DeploymentSummary{
			ID: 2, App: "my-app", Status: "failed", Trigger: ptr("webhook:github"),
			Git: uiex.DeploymentGit{
				Repository: ptr("acme/shop"), Ref: ptr("main"), Commit: ptr(sha),
				CommitMessage: ptr("Switch to pnpm\n\nLonger text"), CommitAuthor: ptr("Ada"),
			},
			Failure:      &uiex.DeploymentFailure{Step: ptr("build"), Category: "npm_build_error", Title: "npm run build failed"},
			CreatedAt:    time.Date(2026, 11, 4, 15, 5, 52, 0, time.UTC),
			DashboardURL: "https://fly.io/apps/my-app/deployments/2",
		},
		Steps: []uiex.DeploymentStep{
			{Name: "build", Description: "Build image", Status: "failed", DurationSeconds: ptr(12.5)},
			{Name: "deploy", Description: "Deploy", Status: "pending"},
		},
		Errors:         []uiex.DeploymentStepError{{Step: "build", Message: "exit 1", Stderr: ptr("Missing script")}},
		GeneratedFiles: []uiex.DeploymentFile{{Path: "Dockerfile", Content: "FROM node"}},
	}
}

func running(step string) *uiex.Deployment {
	return &uiex.Deployment{DeploymentSummary: uiex.DeploymentSummary{ID: 3, App: "my-app", Status: "running", CurrentStep: ptr(step)}}
}

func apiError(status int, message string) error {
	return &uiex.DeploymentsError{StatusCode: status, Message: message}
}

var notFound = apiError(http.StatusNotFound, "not found")

func TestList(t *testing.T) {
	image := uiex.DeploymentSummary{ID: 1, Status: "complete", Trigger: ptr("api:image"), Image: ptr("registry.fly.io/my-app:v1")}
	client := &mock.UiexClient{
		ListDeploymentsFunc: func(_ context.Context, app string, limit int, before int64) (*uiex.DeploymentPage, error) {
			assert.Equal(t, "my-app", app)
			assert.Equal(t, 2, limit)
			assert.Equal(t, int64(9), before)

			return &uiex.DeploymentPage{Deployments: []uiex.DeploymentSummary{failed().DeploymentSummary, image}, NextBefore: ptr(int64(1))}, nil
		},
	}

	got := run(t, client, runList, "list", "--limit", "2", "--before", "9")
	require.NoError(t, got.err)
	assert.Contains(t, got.stdout, "failed (build)")
	assert.Contains(t, got.stdout, "2222bbb Switch to pnpm")
	assert.NotContains(t, got.stdout, "Longer text")
	assert.Contains(t, got.stdout, "registry.fly.io/my-app:v1")
	assert.Contains(t, got.stdout, "push to GitHub")
	assert.Contains(t, got.stdout, "--before 1")

	got = run(t, client, runList, "list", "--limit", "2", "--before", "9", "--json")
	require.NoError(t, got.err)
	var list []map[string]any
	require.NoError(t, json.Unmarshal([]byte(got.stdout), &list))
	require.Len(t, list, 2)
	assert.Equal(t, "webhook:github", list[0]["trigger"])
	assert.Equal(t, sha, list[0]["git"].(map[string]any)["commit"])
	assert.Empty(t, got.stderr)
}

func TestListEmpty(t *testing.T) {
	got := run(t, &mock.UiexClient{}, runList, "list")
	require.NoError(t, got.err)
	assert.Contains(t, got.stdout, "my-app has no GitHub deployments")

	got = run(t, &mock.UiexClient{}, runList, "list", "--json")
	require.NoError(t, got.err)
	assert.Equal(t, "[]\n", got.stdout)
}

func TestShow(t *testing.T) {
	client := &mock.UiexClient{
		GetDeploymentFunc: func(_ context.Context, _, id string, wait time.Duration) (*uiex.Deployment, error) {
			assert.Equal(t, "latest", id)
			assert.Zero(t, wait)

			return ptr(failed()), nil
		},
	}

	got := run(t, client, runShow, "show")
	require.NoError(t, got.err)
	for _, want := range []string{
		"failed (build)", "npm run build failed", "acme/shop", "2222bbb Switch to pnpm", "Ada", "12.5s",
		"Error in build: exit 1\nMissing script", "Dockerfile", "https://fly.io/apps/my-app/deployments/2",
	} {
		assert.Contains(t, got.stdout, want)
	}
	assert.Contains(t, got.stdout, "fly deployments diagnose 2 -a my-app")
}

func TestShowWaitsForTheSameDeployment(t *testing.T) {
	defer func(d time.Duration) { minWaitInterval = d }(minWaitInterval)
	minWaitInterval = 0

	var ids []string
	answers := []*uiex.Deployment{running("build"), running("build"), running("deploy"), ptr(failed())}
	client := &mock.UiexClient{
		GetDeploymentFunc: func(_ context.Context, _, id string, wait time.Duration) (*uiex.Deployment, error) {
			assert.Equal(t, len(ids) > 0, wait > 0, "only the first request answers at once")
			ids = append(ids, id)

			return answers[len(ids)-1], nil
		},
	}

	got := run(t, client, runShow, "show", "--wait", "--json")
	assertExit1(t, got.err)
	assert.Equal(t, []string{"latest", "3", "3", "3"}, ids)
	assert.Equal(t, "Waiting for deployment 3 to finish (Ctrl-C stops waiting, not the deployment)\nDeployment 3: build\nDeployment 3: deploy\n", got.stderr)
	assert.Contains(t, got.stdout, `"status": "failed"`)
}

func TestShowExitStatus(t *testing.T) {
	for _, status := range []string{"complete", "failed", "stopped"} {
		client := &mock.UiexClient{
			GetDeploymentFunc: func(context.Context, string, string, time.Duration) (*uiex.Deployment, error) {
				d := running("")
				d.Status = status

				return d, nil
			},
		}

		got := run(t, client, runShow, "show")
		require.NoError(t, got.err, status)

		got = run(t, client, runShow, "show", "--wait")
		if status == "complete" {
			require.NoError(t, got.err)
		} else {
			assertExit1(t, got.err)
		}
		assert.Contains(t, got.stdout, status)
	}
}

func assertExit1(t *testing.T, err error) {
	t.Helper()
	var exit *flyerr.ExitCodeError
	require.ErrorAs(t, err, &exit)
	assert.Equal(t, 1, exit.Code)
}

func TestShowDoesntWaitForAPlanToBeConfirmed(t *testing.T) {
	requests := 0
	client := &mock.UiexClient{
		GetDeploymentFunc: func(context.Context, string, string, time.Duration) (*uiex.Deployment, error) {
			requests++
			d := running("customize")
			d.PlanStatus = ptr("awaiting_confirmation")

			return d, nil
		},
	}

	got := run(t, client, runShow, "show", "--wait")
	assertExit1(t, got.err)
	assert.Equal(t, 1, requests)
	assert.Contains(t, got.stdout, "running (awaiting confirmation)")
	assert.Contains(t, got.stdout, "confirm its plan")
	assert.Empty(t, got.stderr)
}

func TestLogs(t *testing.T) {
	var query uiex.DeploymentLogsQuery
	answer := &uiex.DeploymentLogs{
		DeploymentID: 2, Status: "failed", Available: true, Truncated: true,
		Lines: []uiex.DeploymentLogLine{{Step: "build", Type: "stderr", Message: "npm ERR!"}},
	}
	client := &mock.UiexClient{
		GetDeploymentLogsFunc: func(_ context.Context, _, id string, q uiex.DeploymentLogsQuery) (*uiex.DeploymentLogs, error) {
			assert.Equal(t, "2", id)
			query = q

			return answer, nil
		},
	}

	got := run(t, client, runLogs, "logs", "2", "--step", "build", "--limit", "50")
	require.NoError(t, got.err)
	assert.Equal(t, uiex.DeploymentLogsQuery{Step: "build", Limit: 50}, query)
	assert.Equal(t, "[build] npm ERR!\n", got.stdout)
	assert.Equal(t, "Older lines were left out.\n", got.stderr)

	got = run(t, client, runLogs, "logs", "2", "--limit", "0")
	require.ErrorContains(t, got.err, "--limit must be from 1 to 5000")

	answer = &uiex.DeploymentLogs{DeploymentID: 2, Status: "failed", UnavailableReason: ptr("temporarily_unavailable")}
	got = run(t, client, runLogs, "logs", "2")
	require.ErrorContains(t, got.err, "aren't available right now")
	assert.Equal(t, uiex.DeploymentLogsQuery{}, query)
	assert.Empty(t, got.stdout)
	assert.Contains(t, flyerr.GetErrorSuggestion(got.err), "Try again later")
}

func TestDiagnose(t *testing.T) {
	client := &mock.UiexClient{
		GetDeploymentDiagnosisFunc: func(_ context.Context, _, id string, lines int) (string, error) {
			assert.Equal(t, "latest", id)
			assert.Equal(t, 0, lines)

			return "# Brief", nil
		},
	}

	got := run(t, client, runDiagnose, "diagnose", "--lines", "0")
	require.NoError(t, got.err)
	assert.Equal(t, "# Brief\n", got.stdout)

	got = run(t, client, runDiagnose, "diagnose", "--lines", "0", "--json")
	require.NoError(t, got.err)
	assert.JSONEq(t, `{"app":"my-app","id":"latest","diagnosis":"# Brief"}`, got.stdout)
}

func TestDeploymentIDIsANumberOrLatest(t *testing.T) {
	for _, id := range []string{"source", "previews", "0", "2/logs"} {
		got := run(t, &mock.UiexClient{}, runShow, "show", id)
		require.ErrorContains(t, got.err, "isn't a deployment ID", id)
	}
}

func TestChangesNeedYesWhenNonInteractive(t *testing.T) {
	// The mock would answer, so an error means nothing was sent.
	for path, runner := range map[string]command.Runner{"create": runCreate, "retry": runRetry, "cancel": runCancel} {
		var args []string
		if path != "create" {
			args = []string{"2"}
		}
		got := run(t, &mock.UiexClient{}, runner, path, args...)
		require.ErrorContains(t, got.err, "--yes flag must be specified", path)
		assert.True(t, prompt.IsNonInteractive(got.err))
	}
}

func TestChanges(t *testing.T) {
	client := &mock.UiexClient{
		CreateDeploymentFunc: func(_ context.Context, app string, in uiex.CreateDeploymentRequest) (*uiex.Deployment, error) {
			assert.Equal(t, uiex.CreateDeploymentRequest{Ref: "dev", Replace: true}, in)

			return running("build"), nil
		},
		RetryDeploymentFunc: func(_ context.Context, _, id string) (*uiex.Deployment, error) {
			assert.Equal(t, "2", id)

			return running("build"), nil
		},
		CancelDeploymentFunc: func(_ context.Context, _, id string) (*uiex.Deployment, error) {
			assert.Equal(t, "latest", id)

			return &uiex.Deployment{DeploymentSummary: uiex.DeploymentSummary{ID: 3, Status: "stopped"}}, nil
		},
	}

	got := run(t, client, runCreate, "create", "--ref", "dev", "--replace", "--yes")
	require.NoError(t, got.err)
	assert.Contains(t, got.stdout, "fly deployments show 3 -a my-app --wait")

	got = run(t, client, runRetry, "retry", "2", "--yes", "--json")
	require.NoError(t, got.err)
	assert.Contains(t, got.stdout, `"id": 3`)

	got = run(t, client, runCancel, "cancel", "latest", "--yes")
	require.NoError(t, got.err)
	assert.Equal(t, "Deployment 3 of my-app is stopped.\n", got.stdout)
}

func TestSourceUpdateSendsOnlyWhatWasPassed(t *testing.T) {
	var sent *uiex.UpdateDeploymentSourceRequest
	client := &mock.UiexClient{
		UpdateDeploymentSourceFunc: func(_ context.Context, _ string, in uiex.UpdateDeploymentSourceRequest) (*uiex.DeploymentSource, error) {
			sent = &in

			return &uiex.DeploymentSource{Repository: "acme/shop", ConfigPath: ptr("fly.staging.toml")}, nil
		},
	}

	got := run(t, client, runSourceUpdate, "source update")
	require.ErrorContains(t, got.err, "nothing to change")
	assert.Nil(t, sent)

	got = run(t, client, runSourceUpdate, "source update", "--branch", "", "--auto-deploy=false")
	require.NoError(t, got.err)
	assert.Equal(t, uiex.UpdateDeploymentSourceRequest{Branch: ptr(""), AutoDeploy: ptr(false)}, *sent)
	assert.Contains(t, got.stdout, "the repository's default branch")
	assert.Contains(t, got.stdout, "Deploy on push:     off")
	assert.Contains(t, got.stdout, "fly.staging.toml")
}

// The API answers the same 404 whatever the reason is.
func TestNotFoundSaysWhatIsMissing(t *testing.T) {
	const (
		noAccess     = "app my-app doesn't exist, or this token has no access to it"
		readOnly     = "this token can read my-app but not deploy it"
		noDeployment = "my-app has no GitHub deployment 2"
	)

	for _, tc := range []struct {
		name          string
		runner        command.Runner
		path          string
		args          []string
		canRead, show bool
		want          string
	}{
		{"show, no access", runShow, "show", []string{"2"}, false, false, noAccess},
		{"show, no deployment", runShow, "show", []string{"2"}, true, false, noDeployment},
		{"show, no deployments", runShow, "show", nil, true, false, "my-app has no GitHub deployments"},
		{"source, no access", runSourceShow, "source show", nil, false, false, noAccess},
		{"source, not linked", runSourceShow, "source show", nil, true, false, "my-app isn't linked to a GitHub repository"},
		{"create, no access", runCreate, "create", []string{"--yes"}, false, false, noAccess},
		{"create, read only", runCreate, "create", []string{"--yes"}, true, false, readOnly},
		{"retry, no deployment", runRetry, "retry", []string{"2", "--yes"}, true, false, noDeployment},
		{"retry, read only", runRetry, "retry", []string{"2", "--yes"}, true, true, readOnly},
		{"cancel, read only", runCancel, "cancel", []string{"2", "--yes"}, true, true, readOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &mock.UiexClient{
				ListDeploymentsFunc: func(context.Context, string, int, int64) (*uiex.DeploymentPage, error) {
					if tc.canRead {
						return &uiex.DeploymentPage{}, nil
					}

					return nil, notFound
				},
				GetDeploymentFunc: func(context.Context, string, string, time.Duration) (*uiex.Deployment, error) {
					if tc.show {
						return ptr(failed()), nil
					}

					return nil, notFound
				},
				GetDeploymentSourceFunc: func(context.Context, string) (*uiex.DeploymentSource, error) { return nil, notFound },
				CreateDeploymentFunc: func(context.Context, string, uiex.CreateDeploymentRequest) (*uiex.Deployment, error) {
					return nil, notFound
				},
				RetryDeploymentFunc:  func(context.Context, string, string) (*uiex.Deployment, error) { return nil, notFound },
				CancelDeploymentFunc: func(context.Context, string, string) (*uiex.Deployment, error) { return nil, notFound },
			}

			got := run(t, client, tc.runner, tc.path, tc.args...)
			require.EqualError(t, got.err, tc.want)
			assert.True(t, flyerr.IsExpected(got.err))
			assert.NotEmpty(t, flyerr.GetErrorSuggestion(got.err))
		})
	}
}

func TestAPIErrorsNameTheFlags(t *testing.T) {
	busy := apiError(http.StatusConflict, `Deployment 1 is still running. Wait for it, cancel it, or pass "replace": true.`)
	client := &mock.UiexClient{
		CreateDeploymentFunc: func(context.Context, string, uiex.CreateDeploymentRequest) (*uiex.Deployment, error) {
			return nil, busy
		},
		RetryDeploymentFunc: func(context.Context, string, string) (*uiex.Deployment, error) { return nil, busy },
		CancelDeploymentFunc: func(context.Context, string, string) (*uiex.Deployment, error) {
			return nil, apiError(http.StatusServiceUnavailable, "Could not stop the deployment; try again.")
		},
		GetDeploymentLogsFunc: func(context.Context, string, string, uiex.DeploymentLogsQuery) (*uiex.DeploymentLogs, error) {
			return nil, &uiex.DeploymentsError{StatusCode: http.StatusTooManyRequests, Message: "Too many requests", RetryAfter: 30 * time.Second}
		},
	}

	got := run(t, client, runCreate, "create", "--yes")
	require.EqualError(t, got.err, "Deployment 1 is still running. Wait for it, cancel it, or pass --replace.")
	assert.True(t, flyerr.IsExpected(got.err))

	got = run(t, client, runRetry, "retry", "2", "--yes")
	require.EqualError(t, got.err, "Deployment 1 is still running. Wait for it or cancel it.")

	got = run(t, client, runCancel, "cancel", "2", "--yes")
	require.EqualError(t, got.err, "Could not stop the deployment; try again.")
	assert.False(t, flyerr.IsExpected(got.err), "a server error is worth reporting")

	got = run(t, client, runLogs, "logs")
	require.EqualError(t, got.err, "Too many requests")
	assert.Equal(t, "Try again in 30s.", flyerr.GetErrorSuggestion(got.err))
}

func TestTriggerText(t *testing.T) {
	assert.Equal(t, "retry (API)", triggerText(ptr("api:retry")))
	assert.Equal(t, "ui_deploy_secrets", triggerText(ptr("ui_deploy_secrets")), "unknown ones stay as they are")
	assert.Empty(t, triggerText(nil))
}
