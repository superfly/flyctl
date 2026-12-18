package sprites

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func limitAPI(t *testing.T, limit map[string]any) *fakeAPI {
	var api *fakeAPI
	api = newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path != "/v1/sprites/dev":
			w.WriteHeader(http.StatusNotFound)
			writeJSONResponse(w, map[string]any{"error": "not_found", "message": "sprite not found"})
		case r.Method == http.MethodPut:
			var body struct {
				SpendLimit *struct {
					AmountCents int `json:"amount_cents"`
				} `json:"spend_limit"`
			}
			api.mu.Lock()
			require.NoError(t, json.Unmarshal([]byte(api.bodies[len(api.bodies)-1]), &body))
			api.mu.Unlock()

			limit["amount_cents"] = nil
			if body.SpendLimit != nil {
				limit["amount_cents"] = body.SpendLimit.AmountCents
				limit["reached"] = body.SpendLimit.AmountCents <= limit["month_spend_cents"].(int)
			}

			writeJSONResponse(w, map[string]any{"name": "dev", "spend_limit": limit})
		default:
			sprite := map[string]any{"name": "dev", "status": "cold"}
			if limit != nil {
				sprite["spend_limit"] = limit
			}

			if limit != nil && limit["reached"] == true {
				sprite["stop_reason"] = map[string]any{"reason": "spend_limit", "at": "2026-12-08T19:00:00Z"}
			}

			writeJSONResponse(w, sprite)
		}
	})

	return api
}

func testLimit(amount any, spent int, reached bool) map[string]any {
	return map[string]any{
		"amount_cents":       amount,
		"month_spend_cents":  spent,
		"spend_estimated_at": "2026-12-08T20:00:00Z",
		"reached":            reached,
		"reached_at":         nil,
	}
}

func limitCommand(t *testing.T, path ...string) *cobra.Command {
	cmd, _, err := newSpendLimit().Find(path)
	require.NoError(t, err)

	return cmd
}

func TestLimitShow(t *testing.T) {
	noLimit := testLimit(nil, 0, false)
	noLimit["month_spend_cents"] = nil

	for _, tc := range []struct {
		limit map[string]any
		want  string
	}{
		{testLimit(5000, 1234, false), "Spend limit:  $50.00\nThis month:   $12.34 estimated usage before credits, not reached\n"},
		{noLimit, "Spend limit:  none. Set one: fly sprites spend-limit set dev <usd>\n"},
		{testLimit(5000, 5120, true), `Spend limit:  $50.00
This month:   $51.20 estimated usage before credits, reached, Sprite stopped
To start it now, raise the limit above this month's usage (fly sprites spend-limit set dev <usd>) or remove it (fly sprites spend-limit remove dev).
`},
	} {
		api := limitAPI(t, tc.limit)

		e := newEnv(t, newSpendLimit(), "dev")
		require.NoError(t, runLimit(e.ctx, testSession(api)))

		assert.Equal(t, []string{"GET /v1/sprites/dev"}, api.requests)
		assert.Equal(t, tc.want, e.out.String())
	}
}

func TestLimitShowJSON(t *testing.T) {
	api := limitAPI(t, testLimit(5000, 1234, false))

	e := newEnv(t, newSpendLimit(), "dev", "--json")
	require.NoError(t, runLimit(e.ctx, testSession(api)))

	assert.JSONEq(t, `{"sprite":"dev","spend_limit":{"amount_cents":5000,"month_spend_cents":1234,
		"spend_estimated_at":"2026-12-08T20:00:00Z","reached":false,"reached_at":null}}`, e.out.String())
}

func TestLimitShowWhereLimitsAreOff(t *testing.T) {
	api := limitAPI(t, nil)

	e := newEnv(t, newSpendLimit(), "dev")
	assert.EqualError(t, runLimit(e.ctx, testSession(api)), "spend limits are not available for Sprite dev")
}

func TestLimitSet(t *testing.T) {
	api := limitAPI(t, testLimit(nil, 1234, false))

	e := newEnv(t, limitCommand(t, "set"), "dev", "50")
	require.NoError(t, runLimitSet(e.ctx, testSession(api)))

	assert.Equal(t, []string{"PUT /v1/sprites/dev"}, api.requests)
	assert.JSONEq(t, `{"spend_limit":{"amount_cents":5000}}`, api.bodies[0])
	assert.Equal(t, "Spend limit set to $50.00 for Sprite dev. The Sprite is stopped while this month's usage before credits is $50.00 or more.\n", e.out.String())

	e = newEnv(t, limitCommand(t, "set"), "dev", "10", "--json")
	require.NoError(t, runLimitSet(e.ctx, testSession(api)))
	assert.JSONEq(t, `{"spend_limit":{"amount_cents":1000}}`, api.bodies[1])
	assert.JSONEq(t, `{"sprite":"dev","spend_limit":{"amount_cents":1000,"month_spend_cents":1234,
		"spend_estimated_at":"2026-12-08T20:00:00Z","reached":true,"reached_at":null}}`, e.out.String())

	e = newEnv(t, limitCommand(t, "set"), "dev", "12")
	require.NoError(t, runLimitSet(e.ctx, testSession(api)))
	assert.Equal(t, "Spend limit set to $12.00 for Sprite dev. The Sprite is stopped while this month's usage before credits is $12.00 or more. This month's usage is already at or above it, so the Sprite stays stopped.\n", e.out.String())

	for _, amount := range []string{"0", "0.00", "1000000.01", "0.055", "1e3", "+5", "1,000", ".5", "5.", "fifty"} {
		e = newEnv(t, limitCommand(t, "set"), "dev", amount)
		assert.EqualError(t, runLimitSet(e.ctx, testSession(api)), "the spend limit is an amount in dollars from 0.01 to 1000000, with up to 2 decimals, such as 50 or 0.05", amount)
	}
	assert.Len(t, api.requests, 3)
}

func TestLimitSetAcceptsCents(t *testing.T) {
	for amount, cents := range map[string]int{"0.05": 5, "0.29": 29, "0.5": 50, "12.50": 1250, "1000000": 100_000_000} {
		api := limitAPI(t, testLimit(nil, 0, false))
		e := newEnv(t, limitCommand(t, "set"), "dev", amount)
		require.NoError(t, runLimitSet(e.ctx, testSession(api)), amount)
		assert.JSONEq(t, fmt.Sprintf(`{"spend_limit":{"amount_cents":%d}}`, cents), api.bodies[0], amount)
		assert.Contains(t, e.out.String(), "Spend limit set to "+usd(cents)+" for Sprite dev.", amount)
	}
}

func TestSpendLimitTakesTheSpriteFlag(t *testing.T) {
	api := limitAPI(t, testLimit(nil, 0, false))

	e := newEnv(t, newSpendLimit(), "--sprite", "dev")
	require.NoError(t, runLimit(e.ctx, testSession(api)))

	e = newEnv(t, limitCommand(t, "set"), "--sprite", "dev", "100")
	require.NoError(t, runLimitSet(e.ctx, testSession(api)))

	e = newEnv(t, limitCommand(t, "remove"), "--sprite", "dev")
	require.NoError(t, runLimitRemove(e.ctx, testSession(api)))

	assert.Equal(t, []string{"GET /v1/sprites/dev", "PUT /v1/sprites/dev", "PUT /v1/sprites/dev"}, api.requests)
	assert.JSONEq(t, `{"spend_limit":{"amount_cents":10000}}`, api.bodies[1])
	assert.JSONEq(t, `{"spend_limit":null}`, api.bodies[2])
}

func TestLimitRemove(t *testing.T) {
	api := limitAPI(t, testLimit(5000, 1234, false))

	e := newEnv(t, limitCommand(t, "clear"), "dev", "--yes")
	require.NoError(t, runLimitRemove(e.ctx, testSession(api)))

	assert.Equal(t, []string{"PUT /v1/sprites/dev"}, api.requests)
	assert.JSONEq(t, `{"spend_limit":null}`, api.bodies[0])
	assert.Equal(t, "Spend limit removed for Sprite dev. If the limit stopped it, it can start again (fly sprites start dev).\n", e.out.String())
}

func TestLimitShowsTheAPIRefusal(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		writeJSONResponse(w, map[string]any{"error": "spend limits are not available here"})
	})

	e := newEnv(t, limitCommand(t, "set"), "dev", "50")
	assert.EqualError(t, runLimitSet(e.ctx, testSession(api)), "spend limits are not available here")

	e = newEnv(t, limitCommand(t, "remove"), "dev")
	assert.EqualError(t, runLimitRemove(e.ctx, testSession(api)), "spend limits are not available here")
}

func TestInfoShowsSpendLimit(t *testing.T) {
	api := limitAPI(t, testLimit(5000, 5120, true))

	e := newEnv(t, newInfo(), "dev")
	require.NoError(t, runInfo(e.ctx, testSession(api)))

	out := e.out.String()
	assert.Contains(t, out, "Status:          stopped (spend limit)\n")
	assert.Contains(t, out, "Spend limit:     $50.00\nThis month:      $51.20 estimated usage before credits, reached, Sprite stopped\n")

	e = newEnv(t, newInfo(), "dev", "--json")
	require.NoError(t, runInfo(e.ctx, testSession(api)))

	var got map[string]any
	require.NoError(t, json.Unmarshal(e.out.Bytes(), &got))
	assert.Equal(t, "cold", got["status"])
	assert.Equal(t, map[string]any{"reason": "spend_limit", "at": "2026-12-08T19:00:00Z"}, got["stop_reason"])
	assert.Equal(t, 5000.0, got["spend_limit"].(map[string]any)["amount_cents"])
}

func TestInfoWithoutSpendLimit(t *testing.T) {
	api := limitAPI(t, nil)

	e := newEnv(t, newInfo(), "dev")
	require.NoError(t, runInfo(e.ctx, testSession(api)))

	assert.Contains(t, e.out.String(), "Status:          cold\n")
	assert.NotContains(t, e.out.String(), "Spend limit")
}

func TestListShowsStopReason(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("alpha")
	beta := api.addSprite("beta")
	beta.info["status"] = "cold"
	beta.info["stop_reason"] = map[string]any{"reason": "spend_limit", "at": "2026-12-08T19:00:00Z"}

	e := newEnv(t, newList())
	e.ios.SetStdoutTTY(true)
	require.NoError(t, runList(e.ctx, api.session()))
	assert.Regexp(t, `alpha\s+│\s+running\s`, e.out.String())
	assert.Regexp(t, `beta\s+│\s+stopped \(spend limit\)\s`, e.out.String())

	e = newEnv(t, newList(), "--json")
	require.NoError(t, runList(e.ctx, api.session()))

	var got struct {
		Sprites []map[string]any `json:"sprites"`
	}
	require.NoError(t, json.Unmarshal(e.out.Bytes(), &got))
	require.Len(t, got.Sprites, 2)
	assert.Nil(t, got.Sprites[0]["stop_reason"])
	assert.Equal(t, "cold", got.Sprites[1]["status"])
	assert.Equal(t, map[string]any{"reason": "spend_limit", "at": "2026-12-08T19:00:00Z"}, got.Sprites[1]["stop_reason"])
}
