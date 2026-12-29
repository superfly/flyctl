package sprites

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// forkAPI answers a fork's requests: the source lookup, a checkpoint and
// the fork itself, whose reply is forkReply.
func forkAPI(t *testing.T, source map[string]any, forkReply ...string) *fakeAPI {
	return newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/sprites/dev":
			writeJSONResponse(w, source)
		case "POST /v1/sprites/dev/checkpoint":
			ndjsonReply(w,
				`{"type":"info","data":"Creating checkpoint..."}`,
				`{"type":"info","data":"  ID: v7"}`,
				`{"type":"complete","data":"done"}`)
		case "POST /v1/sprites/dev/fork":
			ndjsonReply(w, forkReply...)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
	})
}

func TestForkCheckpointsFirst(t *testing.T) {
	api := forkAPI(t, map[string]any{"name": "dev", "organization": "acme"},
		`{"type":"fork","sprite_name":"dev-fork-abc","rootfs_volume_id":"vol","sprite":{"name":"dev-fork-abc"}}`)

	e := newEnv(t, newFork(), "dev")
	require.NoError(t, runFork(e.ctx, testSession(api)))

	assert.Equal(t, []string{"GET /v1/sprites/dev", "POST /v1/sprites/dev/checkpoint", "POST /v1/sprites/dev/fork"}, api.requests)
	assert.JSONEq(t, `{"id":"v7"}`, api.bodies[2])
	assert.Contains(t, e.out.String(), "Checkpoint v7 created\n")
	assert.Contains(t, e.out.String(), "Forked dev into dev-fork-abc (from checkpoint v7)\n")
}

func TestForkFromCheckpointJSONAndUse(t *testing.T) {
	api := forkAPI(t, map[string]any{"name": "dev", "organization": "acme"},
		`{"type":"fork","sprite_name":"scratch","sprite":{"name":"scratch","config":{"ephemeral_disk":true}}}`)

	e := newEnv(t, newFork(), "dev", "--checkpoint", "v3", "--name", "scratch", "--ephemeral-disk", "--use", "--json")
	require.NoError(t, runFork(e.ctx, testSession(api)))

	assert.Equal(t, []string{"GET /v1/sprites/dev", "POST /v1/sprites/dev/fork"}, api.requests)
	assert.JSONEq(t, `{"id":"v3","new_sprite_name":"scratch","ephemeral_disk":true}`, api.bodies[1])
	assert.JSONEq(t, `{
		"source": "dev", "checkpoint": "v3", "sprite_name": "scratch",
		"sprite": {"name": "scratch", "config": {"ephemeral_disk": true}}
	}`, e.out.String())

	data, err := os.ReadFile(filepath.Join(e.workDir, ".sprite"))
	require.NoError(t, err)
	assert.JSONEq(t, `{"organization":"acme","sprite":"scratch"}`, string(data))
}

func TestForkStreamError(t *testing.T) {
	api := forkAPI(t, map[string]any{"name": "dev"},
		`{"type":"error","error":{"code":"checkpoint_not_found","message":"Checkpoint not found."}}`)

	e := newEnv(t, newFork(), "dev", "--checkpoint", "v99")
	require.EqualError(t, runFork(e.ctx, testSession(api)),
		"failed to fork sprite dev: Checkpoint not found. (checkpoint_not_found)")
}

func TestForkNeedsTheNewSprite(t *testing.T) {
	api := forkAPI(t, map[string]any{"name": "dev"})

	e := newEnv(t, newFork(), "dev", "--checkpoint", "v1")
	require.EqualError(t, runFork(e.ctx, testSession(api)),
		"failed to fork sprite dev: the Sprites API ended the stream without naming the new sprite")
}

func TestForkRefusals(t *testing.T) {
	for _, tc := range []struct {
		source map[string]any
		want   string
	}{
		{map[string]any{"name": "dev", "backend": "sprites_1"}, "fork is not available for sprite dev, which runs on Sprites 1"},
		{map[string]any{"name": "dev", "config": map[string]any{"ephemeral_disk": true}}, "sprite dev has an ephemeral disk"},
	} {
		api := forkAPI(t, tc.source)

		e := newEnv(t, newFork(), "dev")
		require.ErrorContains(t, runFork(e.ctx, testSession(api)), tc.want)
		assert.Equal(t, []string{"GET /v1/sprites/dev"}, api.requests, "nothing is checkpointed")
	}

	e := newEnv(t, newFork(), "dev", "--name", "Bad_Name")
	require.ErrorContains(t, runFork(e.ctx, &session{}), "invalid --name")
}
