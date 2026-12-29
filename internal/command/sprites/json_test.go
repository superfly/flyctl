package sprites

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The commands that change something print their result, and only their
// result, on stdout with --json; progress goes to stderr.

func decodeJSON(t *testing.T, data string) map[string]any {
	t.Helper()

	var v map[string]any
	require.NoError(t, json.Unmarshal([]byte(data), &v), "stdout is not one JSON object: %q", data)

	return v
}

func TestCreateJSON(t *testing.T) {
	api := newSpritesAPI(t)

	e := newEnv(t, newCreate(), "--yes", "--json", "my-sprite")
	require.NoError(t, runCreate(e.ctx, api.session()))

	got := decodeJSON(t, e.out.String())
	assert.Equal(t, "my-sprite", got["name"])
	assert.Equal(t, "https://my-sprite.sprites.app", got["url"])
	assert.Contains(t, e.errOut.String(), "Creating sprite my-sprite")
}

func TestDestroyJSON(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	e := newEnv(t, newDestroy(), "--yes", "--json", "dev")
	require.NoError(t, runDestroy(e.ctx, testSession(api)))
	assert.JSONEq(t, `{"sprite":"dev","destroyed":true}`, e.out.String())
}

func TestUseJSON(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("dev")

	e := newEnv(t, newUse(), "--json", "dev")
	require.NoError(t, runUse(e.ctx, api.session()))
	assert.JSONEq(t, `{"sprite":"dev","organization":"acme"}`, e.out.String())
}

func TestConfigShowJSON(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("dev")

	e := newEnv(t, newConfig(), "--json", "dev")
	require.NoError(t, runConfigShow(e.ctx, api.session()))
	assert.JSONEq(t, `{"sprite":"dev","url_auth":"sprite","private_access":"admins","labels":[],"required_labels":[]}`, e.out.String())
}

func TestConfigUpdateJSON(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, map[string]any{
			"name":         "dev",
			"url_settings": map[string]any{"auth": "public"},
			"labels":       []string{"env:prod"},
		})
	})

	e := newEnv(t, newConfigUpdate(), "-y", "--sprite", "dev", "--url-auth", "public", "--label", "env:prod", "--json")
	require.NoError(t, runConfigUpdate(e.ctx, testSession(api)))

	assert.Equal(t, []string{"GET /v1/sprites/dev", "PUT /v1/sprites/dev", "GET /v1/sprites/dev"}, api.requests)
	assert.JSONEq(t, `{"sprite":"dev","url_auth":"public","private_access":"admins","labels":["env:prod"],"required_labels":[]}`, e.out.String())
}

func TestURLJSON(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("dev")

	e := newEnv(t, newURL(), "--json", "dev")
	require.NoError(t, runURL(e.ctx, api.session()))
	assert.JSONEq(t, `{"sprite":"dev","url":"https://dev.sprites.app","auth":"sprite"}`, e.out.String())
}

func TestCheckpointCreateJSON(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("dev")

	e := newEnv(t, newCheckpointCreate(), "--auto-confirm", "--sprite", "dev", "--json")
	require.NoError(t, runCheckpointCreate(e.ctx, api.session()))
	assert.JSONEq(t, `{"sprite":"dev","checkpoint":"v1"}`, e.out.String())
}

func TestRestoreJSON(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("dev").checkpoints = []map[string]any{{"id": "v1"}}

	for _, cmd := range []*cobra.Command{newRestore(), newCheckpointRestore()} {
		e := newEnv(t, cmd, "--sprite", "dev", "--yes", "--json", "v1")
		require.NoError(t, runRestore(e.ctx, api.session()))
		assert.JSONEq(t, `{"sprite":"dev","checkpoint":"v1"}`, e.out.String())
	}
}

// answer makes confirmation prompts answer yes or no for the rest of the test.
func answer(t *testing.T, yes bool) {
	t.Helper()

	original := confirmPrompt
	confirmPrompt = func(context.Context, string) (bool, error) { return yes, nil }

	t.Cleanup(func() { confirmPrompt = original })
}

func TestDeclinedConfirmationKeepsStdoutForJSON(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
	})
	answer(t, false)

	for _, tc := range []struct {
		cmd  *cobra.Command
		run  func(context.Context, *session) error
		args []string
	}{
		{newDestroy(), runDestroy, []string{"dev"}},
		{newCheckpointDelete(), runCheckpointDelete, []string{"--sprite", "dev", "v1"}},
		{newRestore(), runRestore, []string{"--sprite", "dev", "v1"}},
	} {
		e := newEnv(t, tc.cmd, append(tc.args, "--json")...)
		require.NoError(t, tc.run(e.ctx, testSession(api)))

		assert.Empty(t, e.out.String(), "%s: stdout is for the JSON result", tc.cmd.Name())
		assert.Equal(t, "Cancelled.\n", e.errOut.String(), tc.cmd.Name())
	}
}

func TestFilePushJSON(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("dev")
	src := localTree(t, map[string]string{"app.conf": "port=1"})

	e := newEnv(t, newFilePush(), "--sprite", "dev", "--json", filepath.Join(src, "app.conf"), "/tmp/app.conf")
	require.NoError(t, runFilePush(e.ctx, api.session()))
	assert.JSONEq(t, `{"copied":["/tmp/app.conf"],"skipped":[]}`, e.out.String())
}

func TestFilePullJSONReportsSkipped(t *testing.T) {
	api := newSpritesAPI(t)
	sp := api.addSprite("dev")
	sp.putFile("/srv/app/a.txt", "A", "644")
	sp.unreadable["/srv/app/dangling"] = true

	dest := filepath.Join(t.TempDir(), "out")

	e := newEnv(t, newFilePull(), "--sprite", "dev", "-r", "--json", "/srv/app", dest)
	err := runFilePull(e.ctx, api.session())
	require.ErrorContains(t, err, `1 entries could not be copied; they are listed in "skipped"`)

	var got transferLog
	require.NoError(t, json.Unmarshal(e.out.Bytes(), &got))
	assert.Equal(t, []string{filepath.Join(dest, "a.txt")}, got.Copied)
	require.Len(t, got.Skipped, 1)
	assert.Equal(t, "/srv/app/dangling", got.Skipped[0].Path)
	assert.NotEmpty(t, got.Skipped[0].Reason)

	_, statErr := os.Stat(filepath.Join(dest, "a.txt"))
	require.NoError(t, statErr)
}
