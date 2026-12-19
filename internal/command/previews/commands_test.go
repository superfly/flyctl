package previews

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
)

func preview() *uiex.Preview {
	ref, sha, id := "feature", "abcdef1234567890", int64(12)
	desc := "Build and start the preview"
	errMsg := "Command exited with status 1"

	return &uiex.Preview{
		PRNumber: 4, State: "failed", HeadRef: &ref, HeadSHA: &sha, LatestBuildID: &id,
		URLs:         []uiex.PreviewURL{{Service: "web", URL: "https://web.example.test", Role: "app"}},
		DashboardURL: "https://fly.io/apps/my-app/previews",
		UpdatedAt:    uiex.PreviewTime{Time: time.Now().Add(-time.Hour)},
		Build: &uiex.PreviewBuild{
			ID: 12, State: "failed", Error: &errMsg, CreatedAt: uiex.PreviewTime{Time: time.Now().Add(-time.Hour)},
			Steps: []uiex.PreviewBuildStep{{Name: "build", Description: &desc, Status: "failed", Errors: []string{errMsg}}},
		},
	}
}

func TestList(t *testing.T) {
	client := &mock.UiexClient{ListPreviewsFunc: func(_ context.Context, app string) ([]uiex.Preview, error) {
		assert.Equal(t, "my-app", app)
		return []uiex.Preview{*preview()}, nil
	}}

	r := runCmd(t, client, newList(), runList)
	require.NoError(t, r.err)
	assert.Contains(t, r.stdout, "#4")
	assert.Contains(t, r.stdout, "feature")
	assert.Contains(t, r.stdout, "https://web.example.test")

	client.ListPreviewsFunc = func(context.Context, string) ([]uiex.Preview, error) { return nil, nil }
	r = runCmd(t, client, newList(), runList)
	require.NoError(t, r.err)
	assert.Equal(t, "my-app has no open previews.\n", r.stdout)
}

func TestShow(t *testing.T) {
	client := &mock.UiexClient{GetPreviewFunc: func(_ context.Context, _ string, pr, wait int) (*uiex.Preview, error) {
		assert.Equal(t, 4, pr)
		assert.Equal(t, 0, wait)
		return preview(), nil
	}}

	r := runCmd(t, client, newShow(), runShow, "#4")
	require.NoError(t, r.err)
	assert.Contains(t, r.stdout, "Pull request: #4\nState:        failed\nCommit:       feature abcdef1\n")
	assert.Contains(t, r.stdout, "URL:          https://web.example.test (web)\n")
	assert.Contains(t, r.stdout, "  failed   Build and start the preview\n           Command exited with status 1\n")
	assert.Contains(t, r.stdout, "Build log: fly previews logs 4\n")

	r = runCmd(t, client, newShow(), runShow, "four")
	assert.EqualError(t, r.err, `"four" isn't a pull request number`)
}

func TestShowWaitsUntilTheBuildSettles(t *testing.T) {
	var waits []int
	client := &mock.UiexClient{GetPreviewFunc: func(_ context.Context, _ string, _ int, wait int) (*uiex.Preview, error) {
		waits = append(waits, wait)
		p := preview()
		p.InProgress = len(waits) < 3
		return p, nil
	}}

	r := runCmd(t, client, newShow(), runShow, "4", "--wait", "5m")
	require.NoError(t, r.err)
	assert.Equal(t, []int{30, 30, 30}, waits)
}

func TestShowAsksAgainWhenTheGatewayGivesUp(t *testing.T) {
	calls := 0
	client := &mock.UiexClient{GetPreviewFunc: func(context.Context, string, int, int) (*uiex.Preview, error) {
		calls++
		if calls == 1 {
			return nil, flyerr.Expected(&uiex.PreviewError{StatusCode: 504, Message: "gateway timeout"})
		}
		return preview(), nil
	}}

	r := runCmd(t, client, newShow(), runShow, "4", "--wait", "5m")
	require.NoError(t, r.err)
	assert.Equal(t, 2, calls)

	// Without --wait, the error is the answer.
	calls = 0
	r = runCmd(t, client, newShow(), runShow, "4")
	assert.EqualError(t, r.err, "gateway timeout")
}

func TestLogs(t *testing.T) {
	desc := "Build and start the preview"
	build := &uiex.PreviewBuild{ID: 12, Target: "preview", State: "failed", Steps: []uiex.PreviewBuildStep{
		{Name: "prepare", Status: "ok", Output: "ready\n"},
		{Name: "build", Description: &desc, Status: "failed", Errors: []string{"exit 1"}, Output: "npm ERR!\n"},
	}}
	var asked []int64
	client := &mock.UiexClient{
		GetPreviewFunc: func(context.Context, string, int, int) (*uiex.Preview, error) { return preview(), nil },
		GetPreviewBuildFunc: func(_ context.Context, _ string, id int64) (*uiex.PreviewBuild, error) {
			asked = append(asked, id)
			copied := *build
			return &copied, nil
		},
		GetPreviewBaselineFunc: func(context.Context, string) (*uiex.PreviewBaseline, error) {
			var b uiex.PreviewBaseline
			require.NoError(t, json.Unmarshal([]byte(`{"baseline":{"id":1,"build_id":9},"building":{"id":10}}`), &b))
			return &b, nil
		},
	}

	r := runCmd(t, client, newLogs(), runLogs, "4")
	require.NoError(t, r.err)
	assert.Equal(t, "Build 12 (preview): failed\n\n== prepare: ok\nready\n\n== Build and start the preview: failed\nerror: exit 1\nnpm ERR!\n", r.stdout)

	r = runCmd(t, client, newLogs(), runLogs, "4", "--step", "build")
	require.NoError(t, r.err)
	assert.NotContains(t, r.stdout, "prepare")

	r = runCmd(t, client, newLogs(), runLogs, "4", "--step", "nope")
	assert.EqualError(t, r.err, `build 12 has no step "nope"; its steps: prepare, build`)

	// The running baseline build wins over the last ready one.
	require.NoError(t, runCmd(t, client, newLogs(), runLogs, "--baseline").err)
	require.NoError(t, runCmd(t, client, newLogs(), runLogs, "--build", "77").err)
	assert.Equal(t, []int64{12, 12, 12, 10, 77}, asked)

	r = runCmd(t, client, newLogs(), runLogs, "4", "--baseline")
	assert.EqualError(t, r.err, "name one of: a pull request number, --baseline or --build <id>")
	r = runCmd(t, client, newLogs(), runLogs)
	assert.Error(t, r.err)
}

func TestRebuild(t *testing.T) {
	var fresh []bool
	client := &mock.UiexClient{RebuildPreviewFunc: func(_ context.Context, _ string, pr int, f bool) (*uiex.Preview, error) {
		fresh = append(fresh, f)
		return preview(), nil
	}}

	r := runCmd(t, client, newRebuild(), runRebuild, "4")
	require.NoError(t, r.err)
	assert.Equal(t, "Rebuilding the preview of #4.\nFollow it: fly previews show 4 --wait 10m -a my-app\n", r.stdout)

	r = runCmd(t, client, newRebuild(), runRebuild, "4", "--fresh-baseline")
	require.NoError(t, r.err)
	assert.Contains(t, r.stdout, "Rebuilding the baseline, then the preview of #4.")
	assert.Equal(t, []bool{false, true}, fresh)
}

func TestApprove(t *testing.T) {
	var approved []string
	waiting := preview()
	waiting.AwaitingApproval = true
	client := &mock.UiexClient{
		GetPreviewFunc: func(context.Context, string, int, int) (*uiex.Preview, error) { return waiting, nil },
		ApprovePreviewFunc: func(_ context.Context, _ string, _ int, sha string) (*uiex.Preview, error) {
			approved = append(approved, sha)
			return waiting, nil
		},
	}

	require.NoError(t, runCmd(t, client, newApprove(), runApprove, "4", "--sha", "deadbeef").err)

	// Without --sha it shows the current commit and asks, which needs a terminal or --yes.
	r := runCmd(t, client, newApprove(), runApprove, "4")
	assert.ErrorContains(t, r.err, "--sha or --yes must be specified")

	require.NoError(t, runCmd(t, client, newApprove(), runApprove, "4", "--yes").err)
	assert.Equal(t, []string{"deadbeef", "abcdef1234567890"}, approved)

	waiting.AwaitingApproval = false
	r = runCmd(t, client, newApprove(), runApprove, "4", "--yes")
	assert.EqualError(t, r.err, "the preview of #4 isn't waiting for approval")
	assert.True(t, flyerr.IsExpected(r.err))
}

func TestRemove(t *testing.T) {
	var removed []int
	client := &mock.UiexClient{
		RemovePreviewFunc: func(_ context.Context, _ string, pr int) error {
			removed = append(removed, pr)
			return nil
		},
		RemoveAllPreviewsFunc: func(_ context.Context, app string) (int, error) {
			assert.Equal(t, "my-app", app)
			return 3, nil
		},
	}

	r := runCmd(t, client, newRemove(), runRemove, "4")
	assert.ErrorContains(t, r.err, "yes flag must be specified")
	assert.Empty(t, removed)

	r = runCmd(t, client, newRemove(), runRemove, "4", "--yes")
	require.NoError(t, r.err)
	assert.Equal(t, []int{4}, removed)

	r = runCmd(t, client, newRemove(), runRemove, "--all", "--yes")
	require.NoError(t, r.err)
	assert.Equal(t, "Removing 3 previews.\n", r.stdout)

	for _, args := range [][]string{{"--yes"}, {"4", "--all", "--yes"}} {
		r = runCmd(t, client, newRemove(), runRemove, args...)
		assert.EqualError(t, r.err, "name a pull request number, or --all")
	}
}

func TestBuild(t *testing.T) {
	state, author := "ready", "octocat"
	client := &mock.UiexClient{
		ListPreviewPullRequestsFunc: func(context.Context, string) ([]uiex.PreviewPullRequest, error) {
			return []uiex.PreviewPullRequest{
				{Number: 7, Title: "Add search", HeadRef: "search", Author: &author},
				{Number: 4, Title: "Fix login", HeadRef: "feature", PreviewState: &state},
			}, nil
		},
		BuildPreviewFunc: func(_ context.Context, _ string, pr int) (*uiex.Preview, error) {
			assert.Equal(t, 7, pr)
			return &uiex.Preview{PRNumber: 7, State: "pending"}, nil
		},
	}

	r := runCmd(t, client, newBuild(), runBuild)
	require.NoError(t, r.err)
	assert.Contains(t, r.stdout, "Add search")
	assert.Contains(t, r.stdout, "none")
	assert.Contains(t, r.stdout, "Build one: fly previews build <pr> -a my-app\n")

	r = runCmd(t, client, newBuild(), runBuild, "7")
	require.NoError(t, r.err)
	assert.Contains(t, r.stdout, "Building the preview of #7.\n")
}

func TestBaseline(t *testing.T) {
	client := &mock.UiexClient{
		GetPreviewBaselineFunc: func(context.Context, string) (*uiex.PreviewBaseline, error) {
			var b uiex.PreviewBaseline
			require.NoError(t, json.Unmarshal([]byte(`{"baseline":{"id":1,"git_sha":"0123456789","build_id":9,"created_at":"2026-12-01T00:00:00Z"},"building":null}`), &b))
			return &b, nil
		},
		RebuildPreviewBaselineFunc: func(context.Context, string) (*uiex.PreviewBuild, error) {
			return &uiex.PreviewBuild{ID: 13, DashboardURL: "https://fly.io/apps/my-app/deployments/13/preview"}, nil
		},
	}

	r := runCmd(t, client, newBaseline(), runBaseline)
	require.NoError(t, r.err)
	assert.Contains(t, r.stdout, "Baseline:  0123456, built ")
	assert.Contains(t, r.stdout, "Build:     9\n")

	r = runCmd(t, client, newBaseline(), runBaseline, "--rebuild")
	require.NoError(t, r.err)
	assert.Contains(t, r.stdout, "Rebuilding the baseline (build 13).\nFollow it: fly previews logs --build 13 -a my-app")
}

func TestCleanup(t *testing.T) {
	called := false
	client := &mock.UiexClient{CleanUpPreviewsFunc: func(context.Context, string) error { called = true; return nil }}

	r := runCmd(t, client, newCleanup(), runCleanup)
	require.NoError(t, r.err)
	assert.True(t, called)
	assert.Contains(t, r.stdout, "Cleanup queued")
}

func TestCheck(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "preview.yml")
	require.NoError(t, os.WriteFile(file, []byte("services: {}\n"), 0o600))

	var sent []uiex.PreviewConfigCheckRequest
	valid := true
	client := &mock.UiexClient{CheckPreviewConfigFunc: func(_ context.Context, _ string, in uiex.PreviewConfigCheckRequest) (*uiex.PreviewConfigCheck, error) {
		sent = append(sent, in)
		var check uiex.PreviewConfigCheck
		body := `{"valid":true,"ref":"pull/4","sha":"0123456789","errors":[],"configuration":{"services":[{"name":"web","port":3000,"protocol":"http","needs":["db"],"public":false}]},"notes":[]}`
		if !valid {
			body = `{"valid":false,"ref":null,"errors":[{"message":"services must define at least one process"}],"notes":["Files weren't checked."]}`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &check))

		return &check, nil
	}}

	r := runCmd(t, client, newCheck(), runCheck, "--pr", "4")
	require.NoError(t, r.err)
	assert.Equal(t, ".fly/preview.yml is valid at pull/4 (0123456).\n  web :3000 http needs db (private)\n", r.stdout)

	valid = false
	r = runCmd(t, client, newCheck(), runCheck, "--file", file)
	assert.EqualError(t, r.err, "the preview configuration isn't valid")
	assert.True(t, flyerr.IsExpected(r.err))
	assert.Equal(t, ".fly/preview.yml isn't valid at the file:\n  services must define at least one process\nNote: Files weren't checked.\n", r.stdout)

	// Still invalid: the check fails, after sending the ref.
	assert.Error(t, runCmd(t, client, newCheck(), runCheck, "--ref", "main").err)
	assert.Equal(t, []uiex.PreviewConfigCheckRequest{{PullRequest: 4}, {Config: "services: {}\n"}, {Ref: "main"}}, sent)

	r = runCmd(t, client, newCheck(), runCheck, "--file", filepath.Join(dir, "missing.yml"))
	assert.ErrorContains(t, r.err, "couldn't read")
}
