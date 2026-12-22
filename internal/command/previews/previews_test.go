package previews

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

type result struct {
	stdout string
	err    error
}

func run(t *testing.T, client *mock.UiexClient, args ...string) result {
	t.Helper()

	return runCmd(t, client, newSettings(), runSettings, args...)
}

// runCmd runs a previews subcommand against client, as app my-app.
func runCmd(t *testing.T, client *mock.UiexClient, cmd *cobra.Command, runner command.Runner, args ...string) result {
	t.Helper()

	require.NoError(t, cmd.ParseFlags(args))

	io, _, out, _ := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), io)
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: slices.Contains(args, "--json")})
	ctx = uiexutil.NewContextWithClient(ctx, client)
	ctx = appconfig.WithName(ctx, "my-app")
	ctx = flagctx.NewContext(ctx, cmd.Flags())

	err := runner(ctx)

	return result{out.String(), err}
}

func settings() *uiex.PreviewSettings {
	repo, public := "acme/web", false

	return &uiex.PreviewSettings{
		Enabled: true, Repository: &repo, PublicRepository: &public,
		PublicURLs: true, MaxRunning: 10, DefaultMaxRunning: 5,
		Trigger: uiex.PreviewTriggerAll,
	}
}

func TestShowSettings(t *testing.T) {
	client := &mock.UiexClient{
		GetPreviewSettingsFunc: func(_ context.Context, app string) (*uiex.PreviewSettings, error) {
			assert.Equal(t, "my-app", app)
			return settings(), nil
		},
		UpdatePreviewSettingsFunc: func(context.Context, string, uiex.PreviewSettingsUpdate) (*uiex.PreviewSettings, error) {
			t.Fatal("no update without flags")
			return nil, nil
		},
	}

	r := run(t, client)
	require.NoError(t, r.err)
	assert.Equal(t, `Repository:   acme/web (private)
Previews:     on
URLs:         public (anyone with the link)
Forks:        not built
Max running:  10 (default 5)
Trigger:      every pull request
`, r.stdout)

	r = run(t, client, "--json")
	require.NoError(t, r.err)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(r.stdout), &got))
	assert.Equal(t, "acme/web", got["repository"])
	assert.Equal(t, 10.0, got["max_running"])
}

func TestShowSettingsWithALabelTrigger(t *testing.T) {
	s := settings()
	s.Trigger, s.Label = uiex.PreviewTriggerLabel, ptr("preview")
	client := &mock.UiexClient{GetPreviewSettingsFunc: func(context.Context, string) (*uiex.PreviewSettings, error) { return s, nil }}

	r := run(t, client)
	require.NoError(t, r.err)
	assert.Contains(t, r.stdout, "Max running:  10 (default 5)\nTrigger:      pull requests labeled \"preview\"\n")

	r = run(t, client, "--json")
	require.NoError(t, r.err)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(r.stdout), &got))
	assert.Equal(t, "label", got["trigger"])
	assert.Equal(t, "preview", got["label"])
}

func TestShowSettingsOffAndWithoutRepository(t *testing.T) {
	s := settings()
	s.Enabled = false
	client := &mock.UiexClient{GetPreviewSettingsFunc: func(context.Context, string) (*uiex.PreviewSettings, error) { return s, nil }}

	r := run(t, client)
	require.NoError(t, r.err)
	assert.Equal(t, "Repository:   acme/web (private)\nPreviews:     off\nTurn them on: fly previews settings --enable -a my-app\n", r.stdout)

	s = &uiex.PreviewSettings{DefaultMaxRunning: 5, MaxRunning: 5}
	r = run(t, client)
	require.NoError(t, r.err)
	assert.Equal(t, "my-app has no connected GitHub repository, so it has no pull request previews.\n", r.stdout)
}

func TestUpdateSettings(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"enable", []string{"--enable"}, `{"enabled":true}`},
		{"disable", []string{"--disable", "--yes"}, `{"enabled":false}`},
		{"public URLs", []string{"--public-urls"}, `{"public_urls":true}`},
		{"private URLs", []string{"--public-urls=false"}, `{"public_urls":false}`},
		{"limit", []string{"--max-running", "3"}, `{"max_running":3}`},
		{"default limit", []string{"--max-running", "default"}, `{"max_running":null}`},
		{"several", []string{"--enable", "--public-urls", "--max-running", "2"}, `{"enabled":true,"public_urls":true,"max_running":2}`},
		{"label trigger", []string{"--trigger", "label", "--label", " preview "}, `{"trigger":"label","label":"preview"}`},
		{"every pull request", []string{"--trigger", "all"}, `{"trigger":"all"}`},
		{"label only", []string{"--label", "needs preview"}, `{"label":"needs preview"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent uiex.PreviewSettingsUpdate
			client := &mock.UiexClient{
				UpdatePreviewSettingsFunc: func(_ context.Context, app string, update uiex.PreviewSettingsUpdate) (*uiex.PreviewSettings, error) {
					assert.Equal(t, "my-app", app)
					sent = update
					return settings(), nil
				},
			}

			r := run(t, client, tc.args...)
			require.NoError(t, r.err)
			body, err := json.Marshal(sent)
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, string(body))
			assert.Contains(t, r.stdout, "Previews:     on\n")
		})
	}
}

func TestUpdateSettingsRefusesBadLimits(t *testing.T) {
	client := &mock.UiexClient{
		UpdatePreviewSettingsFunc: func(context.Context, string, uiex.PreviewSettingsUpdate) (*uiex.PreviewSettings, error) {
			t.Fatal("no request for a bad limit")
			return nil, nil
		},
	}

	for _, value := range []string{"0", "-1", "two", "1.5"} {
		r := run(t, client, "--max-running", value)
		assert.EqualError(t, r.err, `--max-running is a positive number, or "default"`, value)
	}
}

func TestUpdateSettingsRefusesBadTriggers(t *testing.T) {
	client := &mock.UiexClient{
		UpdatePreviewSettingsFunc: func(context.Context, string, uiex.PreviewSettingsUpdate) (*uiex.PreviewSettings, error) {
			t.Fatal("no request for a bad trigger or label")
			return nil, nil
		},
	}

	for _, value := range []string{"", "labels", "ALL"} {
		r := run(t, client, "--trigger", value)
		assert.EqualError(t, r.err, `--trigger is "all" or "label"`, value)
	}

	for _, value := range []string{"", "  "} {
		r := run(t, client, "--trigger", "label", "--label", value)
		assert.EqualError(t, r.err, "--label needs a label name", value)
	}
}

func TestDisableNeedsYesWhenNotInteractive(t *testing.T) {
	client := &mock.UiexClient{
		UpdatePreviewSettingsFunc: func(context.Context, string, uiex.PreviewSettingsUpdate) (*uiex.PreviewSettings, error) {
			t.Fatal("no request without confirmation")
			return nil, nil
		},
	}

	r := run(t, client, "--disable")
	assert.ErrorContains(t, r.err, "yes flag must be specified")
}

func TestShowsTheServersRefusal(t *testing.T) {
	refusal := errors.New("Previews are off: turn them on before setting max_running")
	client := &mock.UiexClient{
		UpdatePreviewSettingsFunc: func(context.Context, string, uiex.PreviewSettingsUpdate) (*uiex.PreviewSettings, error) {
			return nil, refusal
		},
	}

	r := run(t, client, "--max-running", "3")
	assert.Equal(t, refusal, r.err)
	assert.Empty(t, r.stdout)
}
