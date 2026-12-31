package sprites

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/Khan/genqlient/graphql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
)

// flyConnectionReply is a Fly network connection as the API describes it.
var flyConnectionReply = map[string]any{
	"id":              "conn_fly1",
	"provider":        "fly",
	"connection_type": "network",
	"access_policy":   map[string]any{"sprite_labels": []string{"fly"}},
	"provider_info": map[string]any{
		"fly_org_slug": "acme",
		"peer":         map[string]any{"name": "sprites-0a1b2c", "peer_ip": "fdaa::2"},
		"destinations": []map[string]any{{"host": "mydb.flycast", "ports": []int{5432}}, {"host": "*.internal", "ports": []int{}}},
	},
	"sprite_count": 2,
	"updated_at":   "2026-12-15T12:00:00Z",
}

// newFlyNetworkAPI fakes the connection endpoints. The organization has the
// Fly network connection when connected is set, and another connection
// either way. Changes reply with flyConnectionReply.
func newFlyNetworkAPI(t *testing.T, connected bool) *fakeAPI {
	t.Helper()

	return newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/oauth/connections":
			list := []map[string]any{{"id": "conn_gh", "provider": "github", "connection_type": "oauth"}}
			if connected {
				list = append(list, flyConnectionReply)
			}

			writeJSONResponse(w, map[string]any{"connections": list})
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusCreated)
			}

			writeJSONResponse(w, map[string]any{"connection": flyConnectionReply})
		}
	})
}

// stubMintFlyToken makes mintFlyToken return a fixed token, recording the
// organizations it was asked for.
func stubMintFlyToken(t *testing.T) *[]string {
	t.Helper()

	var orgs []string

	original := mintFlyToken
	mintFlyToken = func(_ context.Context, org string) (string, error) {
		orgs = append(orgs, org)
		return "FlyV1 fm2_minted", nil
	}
	t.Cleanup(func() { mintFlyToken = original })

	return &orgs
}

func TestFlyNetworkShow(t *testing.T) {
	api := newFlyNetworkAPI(t, true)

	e := newEnv(t, newFlyNetworkShow())
	require.NoError(t, runFlyNetworkShow(e.ctx, testSession(api)))
	assert.Equal(t, []string{"GET /v1/oauth/connections?provider=fly"}, api.requests)
	assert.Equal(t, []string{""}, api.versions)
	assert.Equal(t, `ID:           conn_fly1
Fly org:      acme
Access:       sprites labeled fly
Destinations: mydb.flycast:5432, *.internal
Sprites in:   2
Updated:      2026-12-15T12:00:00Z
`, e.out.String())

	e = newEnv(t, newFlyNetworkShow(), "--json")
	require.NoError(t, runFlyNetworkShow(e.ctx, testSession(api)))

	var got struct {
		Connection map[string]any `json:"connection"`
	}
	require.NoError(t, json.Unmarshal(e.out.Bytes(), &got))
	assert.Equal(t, "conn_fly1", got.Connection["id"])
}

func TestFlyNetworkShowWithoutConnection(t *testing.T) {
	api := newFlyNetworkAPI(t, false)

	e := newEnv(t, newFlyNetworkShow())
	require.NoError(t, runFlyNetworkShow(e.ctx, testSession(api)))
	assert.Equal(t, "Organization acme has no Fly network connection.\n", e.out.String())

	e = newEnv(t, newFlyNetworkShow(), "--json")
	require.NoError(t, runFlyNetworkShow(e.ctx, testSession(api)))
	assert.JSONEq(t, `{"connection":null}`, e.out.String())
}

// connect creates a Fly.io token itself and sends it, without the API
// version header the /fly routes answer 404 to.
func TestFlyNetworkConnectMintsAToken(t *testing.T) {
	minted := stubMintFlyToken(t)
	api := newFlyNetworkAPI(t, false)

	e := newEnv(t, newFlyNetworkConnect(), "--sprite-label", "fly", "--sprite-label", "prod",
		"--destination", "mydb.flycast:5432", "--destination", "*.internal:8080,8443", "--destination", "*")
	require.NoError(t, runFlyNetworkConnect(e.ctx, testSession(api)))

	assert.Equal(t, []string{"acme"}, *minted)
	assert.Equal(t, []string{"GET /v1/oauth/connections?provider=fly", "POST /v1/oauth/connections/fly"}, api.requests)
	assert.Equal(t, []string{"", ""}, api.versions)
	assert.JSONEq(t, `{
		"token": "FlyV1 fm2_minted",
		"access_policy": {"sprite_labels": ["fly", "prod"]},
		"destinations": [
			{"host": "mydb.flycast", "ports": [5432]},
			{"host": "*.internal", "ports": [8080, 8443]},
			{"host": "*"}
		]
	}`, api.bodies[1])
	assert.Contains(t, e.out.String(), "Connected the Fly private network\nID:           conn_fly1\n")
	assert.Contains(t, e.out.String(), "Creating a Fly.io token for organization acme that expires in 24 hours...\n")
	assert.Contains(t, e.errOut.String(), "It can take about 15 seconds")
	assert.NotContains(t, e.out.String()+e.errOut.String(), "fm2_minted")
}

func TestFlyNetworkConnectWithFlyToken(t *testing.T) {
	minted := stubMintFlyToken(t)
	api := newFlyNetworkAPI(t, false)

	e := newEnv(t, newFlyNetworkConnect(), "--allow-all", "--fly-token", "FlyV1 fm2_given", "--json")
	require.NoError(t, runFlyNetworkConnect(e.ctx, testSession(api)))

	assert.Empty(t, *minted)
	assert.JSONEq(t, `{"token": "FlyV1 fm2_given", "access_policy": {"allow_all": true}}`, api.bodies[1])
	assert.Contains(t, e.out.String(), `"id": "conn_fly1"`)
	assert.NotContains(t, e.out.String()+e.errOut.String(), "fm2_given")
}

// Connecting again replaces the connection, so it needs confirmation.
func TestFlyNetworkConnectReplacing(t *testing.T) {
	minted := stubMintFlyToken(t)
	api := newFlyNetworkAPI(t, true)

	// The prompt warns that replacing it without --destination widens what
	// sprites can reach.
	var asked string

	original := confirmPrompt
	t.Cleanup(func() { confirmPrompt = original })
	confirmPrompt = func(_ context.Context, msg string) (bool, error) {
		asked = msg
		return false, nil
	}

	e := newEnv(t, newFlyNetworkConnect(), "--name-prefix", "worker-")
	require.NoError(t, runFlyNetworkConnect(e.ctx, testSession(api)))
	assert.Contains(t, asked, "Without --destination, sprites it lets in can reach everything on the private network")

	confirmPrompt = original

	e = newEnv(t, newFlyNetworkConnect(), "--name-prefix", "worker-")
	require.ErrorContains(t, runFlyNetworkConnect(e.ctx, testSession(api)), "replacing the Fly network connection needs confirmation")
	assert.Empty(t, *minted)
	assert.Equal(t, []string{"GET /v1/oauth/connections?provider=fly", "GET /v1/oauth/connections?provider=fly"}, api.requests)

	e = newEnv(t, newFlyNetworkConnect(), "--name-prefix", "worker-", "--yes")
	require.NoError(t, runFlyNetworkConnect(e.ctx, testSession(api)))
	assert.Equal(t, "POST /v1/oauth/connections/fly", api.requests[3])
	assert.JSONEq(t, `{"token": "FlyV1 fm2_minted", "access_policy": {"name_prefix": "worker-"}}`, api.bodies[3])
}

// A Sprites token from the environment doesn't name a Fly.io organization to
// create a token in.
func TestFlyNetworkConnectWithSpritesTokenNeedsFlyToken(t *testing.T) {
	minted := stubMintFlyToken(t)
	api := newFlyNetworkAPI(t, false)

	s := testSession(api)
	s.Org = ""

	e := newEnv(t, newFlyNetworkConnect(), "--allow-all")
	require.ErrorContains(t, runFlyNetworkConnect(e.ctx, s), "--fly-token is required when SPRITE_TOKEN is set")
	assert.Empty(t, *minted)
}

func TestFlyNetworkConnectValidation(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "one of --allow-all, --sprite-label or --name-prefix is required"},
		{[]string{"--allow-all", "--sprite-label", "fly"}, "--allow-all cannot be combined"},
		{[]string{"--name-prefix", " "}, "invalid --name-prefix"},
		{[]string{"--allow-all", "--destination", ":5432"}, "the host is empty"},
		{[]string{"--allow-all", "--destination", "db.flycast:http"}, "ports must be numbers"},
		{[]string{"--allow-all", "--destination", "db.flycast:70000"}, "ports must be numbers"},
		{[]string{"--allow-all", "--fly-token", ""}, "invalid --fly-token"},
	} {
		api := newFlyNetworkAPI(t, false)

		e := newEnv(t, newFlyNetworkConnect(), tc.args...)
		require.ErrorContains(t, runFlyNetworkConnect(e.ctx, testSession(api)), tc.want, tc.args)
	}
}

// An organization that has never had Sprites 2 is refused before a token is
// created.
func TestFlyNetworkRefusesSprites1Org(t *testing.T) {
	minted := stubMintFlyToken(t)
	api := newFlyNetworkAPI(t, false)
	api.orgSettings = map[string]any{"macaroon_tokens": false}

	e := newEnv(t, newFlyNetworkConnect(), "--allow-all")
	require.ErrorContains(t, runFlyNetworkConnect(e.ctx, testSession(api)), "not available for organization acme, which runs on Sprites 1")

	e = newEnv(t, newFlyNetworkRotateToken())
	require.ErrorContains(t, runFlyNetworkRotateToken(e.ctx, testSession(api)), "which runs on Sprites 1")

	assert.Empty(t, *minted)
	assert.Empty(t, api.requests)
}

// The API names what went wrong with a bare code, so the command adds advice.
func TestFlyNetworkConnectExplainsAPIErrors(t *testing.T) {
	stubMintFlyToken(t)

	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeJSONResponse(w, map[string]any{"connections": []any{}})
			return
		}

		w.WriteHeader(http.StatusUnprocessableEntity)
		writeJSONResponse(w, map[string]any{"error": "fly_credentials_rejected"})
	})

	e := newEnv(t, newFlyNetworkConnect(), "--allow-all")
	err := runFlyNetworkConnect(e.ctx, testSession(api))
	require.ErrorContains(t, err, "failed to connect the Fly private network: fly_credentials_rejected")
	assert.Contains(t, flyerr.GetErrorSuggestion(err), "can't read the organization")
}

func TestFlyNetworkUpdate(t *testing.T) {
	api := newFlyNetworkAPI(t, true)

	e := newEnv(t, newFlyNetworkUpdate(), "--sprite-label", "fly", "--name-prefix", "worker-")
	require.NoError(t, runFlyNetworkUpdate(e.ctx, testSession(api)))

	assert.Equal(t, []string{"GET /v1/oauth/connections?provider=fly", "PATCH /v1/oauth/connections/conn_fly1"}, api.requests)
	assert.JSONEq(t, `{"access_policy": {"sprite_labels": ["fly"], "name_prefix": "worker-"}}`, api.bodies[1])
	assert.Contains(t, e.out.String(), "Updated the Fly network connection's access policy\n")
}

func TestFlyNetworkUpdateWithoutConnection(t *testing.T) {
	api := newFlyNetworkAPI(t, false)

	e := newEnv(t, newFlyNetworkUpdate(), "--allow-all")
	err := runFlyNetworkUpdate(e.ctx, testSession(api))
	require.ErrorContains(t, err, "organization acme has no Fly network connection")
	assert.Contains(t, flyerr.GetErrorSuggestion(err), "fly sprites fly-network connect")
}

func TestFlyNetworkRotateToken(t *testing.T) {
	minted := stubMintFlyToken(t)
	api := newFlyNetworkAPI(t, true)

	e := newEnv(t, newFlyNetworkRotateToken())
	require.NoError(t, runFlyNetworkRotateToken(e.ctx, testSession(api)))

	assert.Equal(t, []string{"acme"}, *minted)
	assert.Equal(t, []string{"GET /v1/oauth/connections?provider=fly", "PUT /v1/oauth/connections/conn_fly1/fly"}, api.requests)
	assert.Equal(t, []string{"", ""}, api.versions)
	assert.JSONEq(t, `{"token": "FlyV1 fm2_minted"}`, api.bodies[1], "no destinations keeps the current ones")

	e = newEnv(t, newFlyNetworkRotateToken(), "--fly-token", "FlyV1 fm2_given", "--destination", "mydb.flycast:5432")
	require.NoError(t, runFlyNetworkRotateToken(e.ctx, testSession(api)))
	assert.JSONEq(t, `{"token": "FlyV1 fm2_given", "destinations": [{"host": "mydb.flycast", "ports": [5432]}]}`, api.bodies[3])
}

func TestFlyNetworkDisconnect(t *testing.T) {
	api := newFlyNetworkAPI(t, true)

	e := newEnv(t, newFlyNetworkDisconnect())
	require.ErrorContains(t, runFlyNetworkDisconnect(e.ctx, testSession(api)), "needs confirmation")

	e = newEnv(t, newFlyNetworkDisconnect(), "--yes")
	require.NoError(t, runFlyNetworkDisconnect(e.ctx, testSession(api)))
	assert.Equal(t, "DELETE /v1/oauth/connections/conn_fly1", api.requests[len(api.requests)-1])
	assert.Contains(t, e.out.String(), "Disconnected the Fly private network (connection conn_fly1)")
	assert.Contains(t, e.errOut.String(), "'fly wireguard remove acme sprites-0a1b2c'")

	e = newEnv(t, newFlyNetworkDisconnect(), "--yes", "--json")
	require.NoError(t, runFlyNetworkDisconnect(e.ctx, testSession(api)))
	assert.JSONEq(t, `{"id": "conn_fly1", "disconnected": true}`, e.out.String())
}

// mintFlyToken asks for the organization token 'fly tokens create org
// --expiry 24h' makes.
func TestMintFlyToken(t *testing.T) {
	ctx := uiexutil.NewContextWithClient(t.Context(), &mock.UiexClient{
		GetOrganizationFunc: func(_ context.Context, slug string) (*uiex.Organization, error) {
			require.Equal(t, "acme", slug)
			return &uiex.Organization{ID: "org-42", Slug: slug}, nil
		},
	})
	ctx = flyutil.NewContextWithClient(ctx, &mock.Client{GenqClientFunc: func() graphql.Client {
		return mock.GraphQLClient(func(_ context.Context, req *graphql.Request, resp *graphql.Response) error {
			require.Equal(t, "CreateLimitedAccessToken", req.OpName)

			vars, err := json.Marshal(req.Variables)
			require.NoError(t, err)
			assert.JSONEq(t, `{"name":"Sprites Fly network connection","organizationId":"org-42","profile":"deploy_organization","profileParams":{},"expiry":"24h0m0s"}`, string(vars))

			return json.Unmarshal([]byte(`{"createLimitedAccessToken":{"limitedAccessToken":{"tokenHeader":"FlyV1 fm2_new"}}}`), resp.Data)
		})
	}})

	token, err := mintFlyToken(ctx, "acme")
	require.NoError(t, err)
	assert.Equal(t, "FlyV1 fm2_new", token)
}

// A failed mint points at --fly-token, and nothing is sent to Sprites.
func TestFlyNetworkConnectMintFailure(t *testing.T) {
	original := mintFlyToken
	mintFlyToken = func(context.Context, string) (string, error) { return "", errors.New("not authorized") }
	t.Cleanup(func() { mintFlyToken = original })

	api := newFlyNetworkAPI(t, false)

	e := newEnv(t, newFlyNetworkConnect(), "--allow-all")
	err := runFlyNetworkConnect(e.ctx, testSession(api))
	require.ErrorContains(t, err, "failed to create a Fly.io token for organization acme: not authorized")
	assert.Contains(t, flyerr.GetErrorSuggestion(err), "--fly-token")
	assert.Equal(t, []string{"GET /v1/oauth/connections?provider=fly"}, api.requests)
}
