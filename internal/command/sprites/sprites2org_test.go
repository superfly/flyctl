package sprites

import (
	"context"
	"net/http"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// orgCommands are the organization-wide commands that only cover Sprites 2,
// each with arguments enough to reach the API.
var orgCommands = []struct {
	name string
	cmd  func() *cobra.Command
	args []string
	run  func(context.Context, *session) error
}{
	{"grants list", newGrantsList, nil, runGrantsList},
	{"grants get", newGrantsGet, []string{"g1"}, runGrantsGet},
	{"grants create", func() *cobra.Command { return newGrantsPut("create") }, []string{"g1", "--service", "api", "--source", "web"},
		func(ctx context.Context, s *session) error { return runGrantsPut(ctx, s, "create") }},
	{"grants delete", newGrantsDelete, []string{"g1", "--yes"}, runGrantsDelete},
	{"ssh-keys list", newSSHKeysList, nil, runSSHKeysList},
	{"ssh-keys revoke", newSSHKeysRevoke, []string{"SHA256:aaa", "--yes"}, runSSHKeysRevoke},
	{"usage", newUsage, nil, runUsage},
}

func TestOrgCommandsRefuseAnOrganizationThatNeverHadSprites2(t *testing.T) {
	for _, tc := range orgCommands {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("unexpected request %s %s", r.Method, r.URL)
			})
			api.orgSettings = map[string]any{"new_sprite_backend": "fly_machine", "macaroon_tokens": false}

			e := newEnv(t, tc.cmd(), tc.args...)
			err := tc.run(e.ctx, testSession(api))
			require.ErrorContains(t, err, "is not available for organization acme, which runs on Sprites 1")
			assert.Equal(t, 1, api.settingsReads)
			assert.Empty(t, api.requests)
		})
	}
}

func TestOrgCommandsRunForAnOrganizationThatHadSprites2(t *testing.T) {
	// New sprites went back to Sprites 1, but the organization still has
	// Sprites 2 sprites, so the commands still run.
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, map[string]any{"data": []any{}, "start": "a", "end": "b", "usage": []any{}})
	})
	api.orgSettings = map[string]any{"new_sprite_backend": "fly_machine", "macaroon_tokens": true}

	for _, tc := range []struct {
		cmd  func() *cobra.Command
		run  func(context.Context, *session) error
		path string
	}{
		{newGrantsList, runGrantsList, "/v1/service-grants"},
		{newSSHKeysList, runSSHKeysList, "/v1/ssh-keys"},
		{newUsage, runUsage, "/v1/usage"},
	} {
		api.requests = nil

		e := newEnv(t, tc.cmd())
		require.NoError(t, tc.run(e.ctx, testSession(api)), tc.path)
		require.NotEmpty(t, api.requests, tc.path)
		assert.Contains(t, api.requests[0], "GET "+tc.path, tc.path)
	}
}

func TestOrgCheckLetsTheCommandThroughWhenSettingsDontSay(t *testing.T) {
	for name, set := range map[string]func(*fakeAPI){
		// A token that may read usage but not settings.
		"forbidden": func(api *fakeAPI) { api.settingsStatus = http.StatusForbidden },
		"failing":   func(api *fakeAPI) { api.settingsStatus = http.StatusInternalServerError },
		// An API from before the field.
		"no field": func(api *fakeAPI) { api.orgSettings = map[string]any{"new_sprite_backend": "fly_machine"} },
	} {
		t.Run(name, func(t *testing.T) {
			api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
				writeJSONResponse(w, map[string]any{"start": "a", "end": "b", "usage": []any{}})
			})
			set(api)

			e := newEnv(t, newUsage())
			require.NoError(t, runUsage(e.ctx, testSession(api)))
			assert.Equal(t, 1, api.settingsReads)
			require.Len(t, api.requests, 1)
		})
	}
}
