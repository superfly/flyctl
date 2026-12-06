package sprites

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sprites "github.com/superfly/sprites-go"

	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/state"
)

// withFlyJSON loads flyctl's config the way a real run does, with FLY_JSON
// set, so the test covers the environment variable and not just the field.
func withFlyJSON(t *testing.T, e *testEnv) context.Context {
	t.Helper()

	t.Setenv("FLY_JSON", "1")

	cfg, err := config.Load(e.ctx, state.ConfigFile(e.ctx))
	require.NoError(t, err)
	require.True(t, cfg.JSONOutput)

	return config.NewContext(e.ctx, cfg)
}

func TestWriteJSONMatchesFlyctl(t *testing.T) {
	v := map[string]any{"sprite": "dev", "nested": map[string]int{"a": 1}}

	var got, want bytes.Buffer
	require.NoError(t, writeJSON(&got, v))
	require.NoError(t, render.JSON(&want, v))
	assert.Equal(t, want.String(), got.String())
}

func TestFlyJSONEnvSelectsJSON(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("dev")

	e := newEnv(t, newCheckpointCreate(), "--sprite", "dev")
	ctx := withFlyJSON(t, e)

	require.NoError(t, runCheckpointCreate(ctx, api.session()))
	assert.JSONEq(t, `{"sprite":"dev","checkpoint":"v1"}`, e.out.String())
	assert.Contains(t, e.errOut.String(), "Creating checkpoint...", "progress goes to stderr with FLY_JSON")
}

func TestFlyJSONEnvSessionsKill(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"type":"signal","message":"Signaling TERM"}`+"\n")
		io.WriteString(w, `{"type":"complete","exit_code":143}`+"\n")
	})

	e := newEnv(t, newSessionsKill(), "--sprite", "dev", "42")
	ctx := withFlyJSON(t, e)

	require.NoError(t, runSessionsKill(ctx, testSession(api)))
	assert.JSONEq(t, `{"sprite":"dev","session":"42","exit_code":143}`, e.out.String())
	assert.Equal(t, "Signaling TERM\nSession ended with exit status 143\n", e.errOut.String())
}

// Without --json, progress shares stdout with the result.
func TestCheckpointProgressOnStdout(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("dev").checkpoints = []map[string]any{{"id": "v1"}}

	e := newEnv(t, newCheckpointCreate(), "--sprite", "dev")
	require.NoError(t, runCheckpointCreate(e.ctx, api.session()))
	assert.Contains(t, e.out.String(), "Creating checkpoint...")
	assert.Empty(t, e.errOut.String())

	e = newEnv(t, newRestore(), "--sprite", "dev", "--yes", "v1")
	require.NoError(t, runRestore(e.ctx, api.session()))
	assert.Contains(t, e.out.String(), "Restoring checkpoint v1...")
	assert.NotContains(t, e.errOut.String(), "Restoring", "warnings stay on stderr, progress does not")

	e = newEnv(t, newRestore(), "--sprite", "dev", "--yes", "--json", "v1")
	require.NoError(t, runRestore(e.ctx, api.session()))
	assert.JSONEq(t, `{"sprite":"dev","checkpoint":"v1"}`, e.out.String())
	assert.Contains(t, e.errOut.String(), "Restoring checkpoint v1...")
}

func TestSessionsKillYesIsNoop(t *testing.T) {
	cmd := newSessionsKill()
	require.NoError(t, cmd.ParseFlags([]string{"-y", "42"}))

	yes := cmd.Flags().Lookup("yes")
	require.NotNil(t, yes)
	assert.Equal(t, "true", yes.Value.String())
	assert.Contains(t, yes.Usage, "no confirmation to skip")
}

func TestUseUnsetFlyJSON(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("FLY_JSON", "1")

	require.NoError(t, writeSpriteFile(dir, "acme", "dev"))

	var out bytes.Buffer

	cmd := newUse()
	cmd.SetOut(&out)
	require.NoError(t, cmd.ParseFlags([]string{"--unset"}))
	require.NoError(t, cmd.RunE(cmd, nil))

	assert.NoFileExists(t, filepath.Join(dir, ".sprite"))
	assert.JSONEq(t, `{"removed":true}`, out.String())
}

// Every REST call names flyctl and its version, not Go's default client.
func TestRESTCallsSendFlyctlUserAgent(t *testing.T) {
	var agents []string

	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		agents = append(agents, r.Header.Get("User-Agent"))
		writeJSONResponse(w, map[string]any{"name": "dev", "status": "running"})
	})

	e := newEnv(t, newInfo())
	s := testSession(api)
	s.Client = sprites.New("test-token", sprites.WithBaseURL(api.URL), sprites.WithDisableControl(),
		sprites.WithHTTPClient(sessionHTTPClient(e.ctx)))

	_, err := s.Client.GetSprite(e.ctx, "dev")
	require.NoError(t, err)

	resp, err := s.request(e.ctx, http.MethodGet, "/v1/sprites/dev")
	require.NoError(t, err)
	resp.Body.Close() //nolint:errcheck

	var info map[string]any
	require.NoError(t, s.getJSON(e.ctx, "/v1/sprites/dev", &info))

	require.Len(t, agents, 3)
	for _, agent := range agents {
		assert.Equal(t, buildinfo.UserAgent(), agent)
	}
	assert.Regexp(t, `^flyctl/`, agents[0])
}
