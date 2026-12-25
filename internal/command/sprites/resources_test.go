package sprites

import (
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/flyerr"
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

	api.orgSettings = map[string]any{"new_sprite_backend": "fly_machine"}
	e := newEnv(t, newCreate(), "dev")
	require.NoError(t, runCreate(e.ctx, testSession(api)))
	assert.Zero(t, api.settingsReads)
	assert.JSONEq(t, `{"name":"dev"}`, api.bodies[0])
}

func TestCreateWithResourcesOnSprites1Fails(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		writeJSONResponse(w, map[string]any{"name": "dev", "backend": "sprites_1"})
	})

	// The default can change between the settings read and the POST.
	api.orgSettings = map[string]any{"new_sprite_backend": "compute_provider"}
	e := newEnv(t, newCreate(), "dev", "--secret", "TOKEN=abc")
	err := runCreate(e.ctx, testSession(api))
	assert.Equal(t, 1, api.settingsReads)
	require.EqualError(t, err, "created sprite dev, but it runs on Sprites 1, which ignores the requested Sprites 2 settings")
	assert.Contains(t, flyerr.GetErrorSuggestion(err), "'fly sprites destroy dev --org acme'")
	assert.NotContains(t, flyerr.GetErrorSuggestion(err), "--yes", "destroy still asks")
}

// An organization without Sprite secrets has the API ignore them, so the
// create succeeds without them. The reply's secret_env_names says so.
func TestCreateWithSecretsTheAPIIgnoredFails(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		writeJSONResponse(w, map[string]any{"name": "dev", "backend": "sprites_2", "secret_env_names": []string{}})
	})

	e := newEnv(t, newCreate(), "dev", "--secret", "TOKEN=abc", "--secret", "OTHER=def")
	err := runCreate(e.ctx, testSession(api))
	require.EqualError(t, err, "created sprite dev, but the Sprites API did not set its secrets OTHER, TOKEN")
	assert.Contains(t, flyerr.GetErrorSuggestion(err), "'fly sprites destroy dev --org acme'")
	assert.Equal(t, []string{"POST /v1/sprites"}, api.requests)
}

func TestCreateWithSecretsTheAPISet(t *testing.T) {
	for _, reply := range []map[string]any{
		{"name": "dev", "backend": "sprites_2", "secret_env_names": []string{"OTHER", "TOKEN"}},
		// A reply without the field can't say, so it is taken at its word.
		{"name": "dev"},
	} {
		api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusCreated)
			}

			writeJSONResponse(w, reply)
		})

		e := newEnv(t, newCreate(), "dev", "--skip-console", "--secret", "TOKEN=abc", "--secret", "OTHER=def")
		require.NoError(t, runCreate(e.ctx, testSession(api)), reply)
		assert.Contains(t, e.out.String(), "Created sprite dev")
	}
}

func TestResourceFlagValidation(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--max-cpus", "0"}, "invalid --max-cpus 0"},
		{[]string{"--max-ram-gb=-1"}, "invalid --max-ram-gb -1"},
		{[]string{"--max-disk-gb", "NaN"}, "invalid --max-disk-gb NaN"},
		{[]string{"--idle-timeout", "0s"}, "invalid --idle-timeout"},
		{[]string{"--secret", "NOEQUALS"}, "must be NAME=VALUE"},
		{[]string{"--secret", "=value"}, "must be NAME=VALUE"},
	} {
		e := newEnv(t, newCreate(), append([]string{"dev"}, tc.args...)...)
		require.ErrorContains(t, runCreate(e.ctx, &session{}), tc.want, tc.args)
	}

	for _, args := range [][]string{
		{"--auto-idle", "--no-auto-idle"},
		{"--auto-idle", "--warm-when-idle"},
		{"--no-auto-idle", "--warm-when-idle"},
	} {
		e := newEnv(t, newConfigUpdate(), append([]string{"dev"}, args...)...)
		require.ErrorContains(t, runConfigUpdate(e.ctx, &session{}), args[0]+" and "+args[1]+" cannot be combined")
	}

	e := newEnv(t, newCreate(), "dev", "--no-auto-idle", "--warm-when-idle")
	require.ErrorContains(t, runCreate(e.ctx, &session{}), "--no-auto-idle and --warm-when-idle cannot be combined")

	e = newEnv(t, newConfigUpdate(), "dev", "--init", "openrc")
	require.ErrorContains(t, runConfigUpdate(e.ctx, &session{}), `invalid --init "openrc"`)
}

func TestCreateWarmWhenIdle(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
		}

		writeJSONResponse(w, map[string]any{"name": "dev"})
	})

	e := newEnv(t, newCreate(), "dev", "--warm-when-idle", "--skip-console")
	require.NoError(t, runCreate(e.ctx, testSession(api)))
	assert.JSONEq(t, `{"name":"dev","config":{"auto_idle":"warm"}}`, api.bodies[0])
}

func TestConfigUpdateWarmWhenIdle(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		ndjsonReply(w, `{"type":"sprite","name":"dev","config":{"auto_idle":"warm"}}`)
	}))

	e := newEnv(t, newConfigUpdate(), "dev", "--warm-when-idle")
	require.NoError(t, runConfigUpdate(e.ctx, testSession(api)))
	assert.JSONEq(t, `{"config":{"auto_idle":"warm"}}`, api.bodies[1])
	assert.Equal(t, "Updated dev\n", e.out.String())
}

// --init changes what runs as init only from the next cold start, and says so.
func TestConfigUpdateInit(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		ndjsonReply(w, `{"type":"sprite","name":"dev","config":{"init":"none"}}`)
	}))

	e := newEnv(t, newConfigUpdate(), "dev", "--init", "none")
	require.NoError(t, runConfigUpdate(e.ctx, testSession(api)))
	assert.Equal(t, []string{"GET /v1/sprites/dev", "PUT /v1/sprites/dev"}, api.requests)
	assert.JSONEq(t, `{"config":{"init":"none"}}`, api.bodies[1])
	assert.Equal(t, "Updated dev\nThe init change takes effect at the sprite's next cold start.\n", e.out.String())

	e = newEnv(t, newConfigUpdate(), "dev", "--init", "systemd", "--max-cpus", "2")
	require.NoError(t, runConfigUpdate(e.ctx, testSession(api)))
	assert.JSONEq(t, `{"config":{"init":"systemd","max_cpus":2}}`, api.bodies[3])
}

func TestConfigUpdateInitRefusesSprites1(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_1", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
	}))

	e := newEnv(t, newConfigUpdate(), "dev", "--init", "none")
	require.ErrorContains(t, runConfigUpdate(e.ctx, testSession(api)), "which runs on Sprites 1")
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
	assert.Contains(t, e.out.String(), "CPU, memory and disk changes take effect at the sprite's next cold start.")
}

func TestConfigUpdateIdleOnlyAppliesAtOnce(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		ndjsonReply(w, `{"type":"sprite","name":"dev","config":{"idle_timeout_ms":1800000}}`)
	}))

	e := newEnv(t, newConfigUpdate(), "dev", "--idle-timeout", "30m")
	require.NoError(t, runConfigUpdate(e.ctx, testSession(api)))

	assert.JSONEq(t, `{"config":{"idle_timeout_ms":1800000}}`, api.bodies[1])
	assert.Equal(t, "Updated dev\n", e.out.String())
}

func TestConfigUpdateResourcesWithLabelsSendsBoth(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		ndjsonReply(w, `{"type":"sprite","name":"dev","config":{"max_cpus":2}}`)
	}))

	e := newEnv(t, newConfigUpdate(), "dev", "--label", "env:prod", "--max-cpus", "2")
	require.NoError(t, runConfigUpdate(e.ctx, testSession(api)))

	// The current labels, then resources first: a refusal there leaves
	// the labels as they were.
	assert.Equal(t, []string{"GET /v1/sprites/dev", "GET /v1/sprites/dev", "PUT /v1/sprites/dev", "PUT /v1/sprites/dev"}, api.requests)
	assert.JSONEq(t, `{"config":{"max_cpus":2}}`, api.bodies[2])
	assert.JSONEq(t, `{"labels":["env:prod"]}`, api.bodies[3])
}

func TestConfigUpdateResourcesThenSettingsFailing(t *testing.T) {
	var puts atomic.Int32

	// The second PUT, with the labels, is refused.
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		if puts.Add(1) == 2 {
			w.WriteHeader(http.StatusForbidden)
			writeJSONResponse(w, map[string]any{"error": "labels are restricted"})

			return
		}

		ndjsonReply(w, `{"type":"sprite","name":"dev","config":{"max_cpus":2}}`)
	}))

	e := newEnv(t, newConfigUpdate(), "dev", "--label", "env:prod", "--max-cpus", "2")
	require.EqualError(t, runConfigUpdate(e.ctx, testSession(api)),
		"updated sprite dev's resources, but failed to update its labels: labels are restricted")
}

// The API can't take URL settings in the same request as the access policy,
// so a refusal of the second names what was and wasn't changed.
func TestConfigUpdateAccessThenURLSettingsFailing(t *testing.T) {
	var puts atomic.Int32

	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		if puts.Add(1) == 2 {
			w.WriteHeader(http.StatusBadRequest)
			writeJSONResponse(w, map[string]any{"error": "invalid url_settings"})

			return
		}

		ndjsonReply(w, `{"type":"sprite","name":"dev"}`)
	}))

	e := newEnv(t, newConfigUpdate(), "dev", "--required-label", "team:web", "--max-cpus", "2",
		"--url-auth", "public", "--label", "env:prod", "--clear-labels")
	require.EqualError(t, runConfigUpdate(e.ctx, testSession(api)),
		"updated sprite dev's resources and access settings, but failed to update its labels and URL settings: invalid url_settings")
}

func TestConfigUpdateResourcesJSON(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		ndjsonReply(w, `{"type":"sprite","name":"dev","config":{"max_cpus":2,"idle_timeout_ms":60000}}`)
	}))

	e := newEnv(t, newConfigUpdate(), "dev", "--idle-timeout", "1m", "--json")
	require.NoError(t, runConfigUpdate(e.ctx, testSession(api)))

	assert.JSONEq(t, `{"config":{"idle_timeout_ms":60000}}`, api.bodies[1])
	assert.JSONEq(t, `{
		"sprite": "dev", "url_auth": "sprite", "private_access": "admins", "labels": [], "required_labels": [],
		"resources": {"max_cpus": 2, "idle_timeout_ms": 60000}
	}`, e.out.String())
}

func TestConfigUpdateResourcesNeedsTheUpdatedSprite(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		ndjsonReply(w)
	}))

	e := newEnv(t, newConfigUpdate(), "dev", "--max-cpus", "2")
	require.EqualError(t, runConfigUpdate(e.ctx, testSession(api)),
		"failed to update sprite: the Sprites API ended the stream without the updated sprite")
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

func TestCreateBackend(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings map[string]any
		status   int
		block    bool
	}{
		{"Sprites 1", map[string]any{"new_sprite_backend": "fly_machine"}, 0, true},
		{"mixed", map[string]any{"new_sprite_backend": "fly_machine", "macaroon_tokens": true}, 0, true},
		{"Sprites 2", map[string]any{"new_sprite_backend": "compute_provider"}, 0, false},
		{"scoped token", nil, http.StatusForbidden, false},
		{"unavailable", nil, http.StatusServiceUnavailable, false},
		{"missing backend", map[string]any{"macaroon_tokens": false}, 0, false},
		{"unknown backend", map[string]any{"new_sprite_backend": "other"}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var api *fakeAPI
			api = newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					assert.Equal(t, 1, api.settingsReads)
					w.WriteHeader(http.StatusCreated)
				}
				writeJSONResponse(w, map[string]any{"name": "probe", "backend": "sprites_2"})
			})
			api.orgSettings, api.settingsStatus = tc.settings, tc.status
			e := newEnv(t, newCreate(), "probe", "--skip-console", "--max-cpus", "1", "--max-ram-gb", "1", "--idle-timeout", "10s")
			err := runCreate(e.ctx, testSession(api))
			assert.Equal(t, 1, api.settingsReads)
			if tc.block {
				assert.Empty(t, api.requests)
				require.ErrorContains(t, err, "requires Sprites 2")
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{"POST /v1/sprites", "GET /v1/sprites/probe"}, api.requests)
			assert.JSONEq(t, `{"name":"probe","config":{"max_cpus":1,"max_ram_gb":1,"idle_timeout_ms":10000}}`, api.bodies[0])
		})
	}
}
