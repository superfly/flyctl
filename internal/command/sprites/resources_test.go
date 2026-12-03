package sprites

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateWithResources(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
		}

		writeJSONResponse(w, map[string]any{"name": "dev", "url": "https://dev.sprites.app"})
	})

	e := newEnv(t, newCreate(), "dev",
		"--label", "env:dev",
		"--max-cpus", "4", "--max-ram-gb", "8.5", "--max-disk-gb", "50",
		"--idle-timeout", "10m", "--no-auto-idle", "--ephemeral-disk",
		"--secret", "TOKEN=abc=def", "--secret", "EMPTY=")
	require.NoError(t, runCreate(e.ctx, testSession(api)))

	assert.Equal(t, []string{"POST /v1/sprites", "GET /v1/sprites/dev"}, api.requests)
	assert.JSONEq(t, `{
		"name": "dev",
		"labels": ["env:dev"],
		"config": {"max_cpus": 4, "max_ram_gb": 8.5, "max_disk_gb": 50, "idle_timeout_ms": 600000, "auto_idle": false, "ephemeral_disk": true},
		"secrets": {"TOKEN": "abc=def", "EMPTY": ""}
	}`, api.bodies[0])
	assert.Contains(t, e.out.String(), "Created sprite dev")
}

func TestCreateWithoutResourcesUsesTheSDK(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
		}

		writeJSONResponse(w, map[string]any{"name": "dev"})
	})

	e := newEnv(t, newCreate(), "dev")
	require.NoError(t, runCreate(e.ctx, testSession(api)))
	assert.NotContains(t, api.bodies[0], "config")
}

func TestResourceFlagValidation(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--max-cpus", "0"}, "invalid --max-cpus 0"},
		{[]string{"--max-ram-gb=-1"}, "invalid --max-ram-gb -1"},
		{[]string{"--idle-timeout", "0s"}, "invalid --idle-timeout"},
		{[]string{"--secret", "NOEQUALS"}, "must be NAME=VALUE"},
		{[]string{"--secret", "=value"}, "must be NAME=VALUE"},
	} {
		e := newEnv(t, newCreate(), append([]string{"dev"}, tc.args...)...)
		require.ErrorContains(t, runCreate(e.ctx, &session{}), tc.want, tc.args)
	}

	e := newEnv(t, newConfigUpdate(), "dev", "--auto-idle", "--no-auto-idle")
	require.ErrorContains(t, runConfigUpdate(e.ctx, &session{}), "cannot be combined")
}

func TestConfigUpdateResources(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		ndjsonReply(w, `{"type":"sprite","name":"dev","config":{"max_cpus":2,"max_ram_gb":16,"auto_idle":true}}`)
	}))

	e := newEnv(t, newConfigUpdate(), "dev", "--max-ram-gb", "16", "--auto-idle")
	require.NoError(t, runConfigUpdate(e.ctx, testSession(api)))

	assert.Equal(t, []string{"GET /v1/sprites/dev", "PUT /v1/sprites/dev"}, api.requests)
	assert.JSONEq(t, `{"config":{"max_ram_gb":16,"auto_idle":true}}`, api.bodies[1])
	assert.Contains(t, e.out.String(), "Updated dev\n")
	assert.Contains(t, e.out.String(), "next cold start")
}

func TestConfigUpdateResourcesWithLabelsSendsBoth(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		ndjsonReply(w, `{"type":"sprite","name":"dev","config":{"max_cpus":2}}`)
	}))

	e := newEnv(t, newConfigUpdate(), "dev", "--label", "env:prod", "--max-cpus", "2")
	require.NoError(t, runConfigUpdate(e.ctx, testSession(api)))

	assert.Equal(t, []string{"GET /v1/sprites/dev", "PUT /v1/sprites/dev", "PUT /v1/sprites/dev"}, api.requests)
	assert.JSONEq(t, `{"labels":["env:prod"]}`, api.bodies[1])
	assert.JSONEq(t, `{"config":{"max_cpus":2}}`, api.bodies[2])
}

func TestConfigUpdateResourcesStreamError(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		ndjsonReply(w, `{"type":"error","error":{"code":"invalid_config","message":"max_disk_gb cannot shrink"}}`)
	}))

	e := newEnv(t, newConfigUpdate(), "dev", "--max-disk-gb", "10")
	require.EqualError(t, runConfigUpdate(e.ctx, testSession(api)),
		"failed to update sprite: max_disk_gb cannot shrink (invalid_config)")
}

func TestConfigUpdateResourcesRefusesSprites1(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_1", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
	}))

	// Nothing changes, not even the labels, when the resources can't.
	e := newEnv(t, newConfigUpdate(), "dev", "--label", "env:prod", "--max-cpus", "2")
	require.ErrorContains(t, runConfigUpdate(e.ctx, testSession(api)), "which runs on Sprites 1")
}
