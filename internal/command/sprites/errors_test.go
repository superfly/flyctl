package sprites

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag/flagnames"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/uiex"
)

// withAccessTokenFlag gives cmd the global --access-token flag, which the
// root command normally supplies.
func withAccessTokenFlag(cmd *cobra.Command) *cobra.Command {
	cmd.Flags().StringP(flagnames.AccessToken, "t", "", "")

	return cmd
}

func TestRequireSessionExplainsDashTOnCommandsWithTTY(t *testing.T) {
	// exec stops parsing flags at its first argument, so docker-style -t
	// hands --access-token whatever follows it.
	for _, args := range [][]string{
		{"-t", "--", "sh"},
		{"-t", "bash"},
		{"-t", "/bin/bash"},
		{"-ti", "bash"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			cmd := withAccessTokenFlag(newExec())
			e := newEnv(t, cmd, args...)
			given, err := cmd.Flags().GetString(flagnames.AccessToken)
			require.NoError(t, err)

			_, err = requireSession(e.ctx)
			require.ErrorContains(t, err, "can't be used by sprites commands")

			hint := flyerr.GetErrorSuggestion(err)
			assert.Contains(t, hint, "-t is short for --access-token, so it took \""+given+"\" as the token")
			assert.Contains(t, hint, "--tty")
		})
	}
}

func TestRequireSessionNeverEchoesAPossibleCredential(t *testing.T) {
	// A legacy personal token isn't a macaroon. It must not be printed, on
	// exec (which has --tty) or anywhere else.
	const secret = "a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0"

	for _, tc := range []struct {
		name string
		cmd  *cobra.Command
		args []string
	}{
		{"exec", newExec(), []string{"-t", secret, "--", "make", "test"}},
		{"list", newList(), []string{"-t", secret}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, withAccessTokenFlag(tc.cmd), tc.args...)

			_, err := requireSession(e.ctx)
			require.ErrorContains(t, err, "can't be used by sprites commands")
			assert.NotContains(t, err.Error(), secret)
			assert.NotContains(t, flyerr.GetErrorSuggestion(err), secret)
		})
	}
}

func TestCouldBeCredential(t *testing.T) {
	for given, want := range map[string]bool{
		"bash":                    false,
		"i":                       false,
		"/bin/bash":               false,
		"--":                      false,
		"--json":                  false,
		"--a-very-long-flag-name": false,
		"0123456789abcdef":        false,
		"0123456789abcdefg":       true,
	} {
		assert.Equal(t, want, couldBeCredential(given), given)
	}
}

func TestRequireSessionDoesNotSuggestTTYWhereThereIsNone(t *testing.T) {
	// 'fly sprites list -t --json' takes "--json" as the token, but list
	// has no --tty to suggest.
	e := newEnv(t, withAccessTokenFlag(newList()), "-t", "--json")

	_, err := requireSession(e.ctx)
	require.Error(t, err)

	hint := flyerr.GetErrorSuggestion(err)
	assert.Contains(t, hint, `took "--json" as the token`)
	assert.NotContains(t, hint, "--tty")
}

func TestRequireSessionExplainsBadAccessToken(t *testing.T) {
	e := newEnv(t, withAccessTokenFlag(newList()), "--access-token", "not-a-token")

	_, err := requireSession(e.ctx)
	require.ErrorContains(t, err, "can't be used by sprites commands")
	assert.Contains(t, flyerr.GetErrorSuggestion(err), "fly tokens create")
	assert.NotContains(t, flyerr.GetErrorSuggestion(err), "--tty")
}

func TestRequireSessionExplainsUserToken(t *testing.T) {
	// A real Fly.io user token, just not one sprites can mint from.
	e := newEnv(t, withAccessTokenFlag(newExec()), "-t", "fo1_abc", "--", "sh")

	_, err := requireSession(e.ctx)
	require.ErrorContains(t, err, "can't be used by sprites commands")
	assert.NotContains(t, err.Error(), "not a Fly.io token")

	hint := flyerr.GetErrorSuggestion(err)
	assert.Contains(t, hint, "user token")
	assert.Contains(t, hint, "macaroon")
	assert.NotContains(t, hint, "--tty", "a real token isn't a mistyped --tty")
}

func mintFailsWith(t *testing.T, msg string) {
	t.Helper()

	original := createToken
	t.Cleanup(func() { createToken = original })

	createToken = func(context.Context, string, string, string) (string, error) {
		return "", errors.New(msg)
	}
}

func TestNewSessionSuggestsOrgCheckOnUnauthorizedMint(t *testing.T) {
	e := newEnv(t, newList(), "--org", "typo-org")
	mintFailsWith(t, "unauthorized (status 401)")

	_, err := newSession(e.ctx)
	require.ErrorContains(t, err, "failed to get a Sprites token for organization typo-org")

	hint := flyerr.GetErrorSuggestion(err)
	assert.Contains(t, hint, "fly orgs list")
	assert.Contains(t, hint, "typo-org")
	assert.Contains(t, hint, "fly auth login")
}

func TestNewSessionUnauthorizedMintWithSuppliedTokenPointsAtIt(t *testing.T) {
	e := newEnv(t, newList(), "--org", "acme")
	t.Setenv(config.APITokenEnvKey, "fm2_ci")
	mintFailsWith(t, "unauthorized (status 401)")

	_, err := newSession(e.ctx)
	require.Error(t, err)

	// Logging in doesn't change the token this run uses.
	hint := flyerr.GetErrorSuggestion(err)
	assert.NotContains(t, hint, "fly auth login")
	assert.Contains(t, hint, config.APITokenEnvKey)
}

func TestNewSessionMintFailureOtherThanUnauthorizedHasNoOrgHint(t *testing.T) {
	e := newEnv(t, newList(), "--org", "acme")
	mintFailsWith(t, "server error (status 500)")

	_, err := newSession(e.ctx)
	require.Error(t, err)
	assert.Empty(t, flyerr.GetErrorSuggestion(err))
}

func TestResolveOrgSaysSpriteIsMissingWhenNothingNamesOne(t *testing.T) {
	orgs := []uiex.Organization{
		{Slug: "personal", RawSlug: "alex-123", Personal: true},
		{Slug: "acme", RawSlug: "acme"},
	}

	// info, with no .sprite, no --sprite and no argument.
	e := newEnv(t, newInfo())
	_, err := resolveOrg(withOrgs(e.ctx, orgs...))
	require.ErrorIs(t, err, errNoSprite)
	assert.Contains(t, flyerr.GetErrorSuggestion(err), "fly sprites use <sprite> --org <org>")

	// Naming the sprite leaves the organization as the missing piece.
	e = newEnv(t, newInfo(), "dev")
	_, err = resolveOrg(withOrgs(e.ctx, orgs...))
	require.ErrorContains(t, err, "no organization specified")

	e = newEnv(t, newInfo(), "--sprite", "dev")
	_, err = resolveOrg(withOrgs(e.ctx, orgs...))
	require.ErrorContains(t, err, "no organization specified")

	// list acts on an organization, not a sprite, even with its hidden
	// --sprite.
	e = newEnv(t, newList())
	_, err = resolveOrg(withOrgs(e.ctx, orgs...))
	require.ErrorContains(t, err, "no organization specified")
}

func TestResolveOrgSpriteFileWithoutOrgOnlyLacksOrg(t *testing.T) {
	// A .sprite file may name a sprite and no organization.
	e := newEnv(t, newInfo())
	writeFile(t, e.workDir, ".sprite", `{"sprite":"dev"}`)

	_, err := resolveOrg(withOrgs(e.ctx,
		uiex.Organization{Slug: "personal", RawSlug: "alex-123", Personal: true},
		uiex.Organization{Slug: "acme", RawSlug: "acme"},
	))
	require.ErrorContains(t, err, "no organization specified")
	require.NotErrorIs(t, err, errNoSprite)
}

func TestListAcceptsHiddenSpriteFlag(t *testing.T) {
	// Scripts that pass -s to every sprites command keep working.
	cmd := newList()
	require.NoError(t, cmd.ParseFlags([]string{"-s", "dev"}))
	assert.True(t, cmd.Flags().Lookup(spriteFlagName).Hidden)
}

func TestListErrorsSayListingFailedOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		// A rejected token is a transport error the SDK already prefixes.
		{"unauthorized", http.StatusUnauthorized, `{"error":"authentication failed"}`},
		// Other API errors come back from the SDK bare.
		{"server error", http.StatusInternalServerError, `{"error":"internal"}`},
		{"forbidden", http.StatusForbidden, `{"message":"forbidden"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})

			e := newEnv(t, newList())
			err := runList(e.ctx, testSession(api))
			require.Error(t, err)
			assert.Equal(t, 1, strings.Count(err.Error(), "failed to list sprites"), err.Error())
		})
	}
}

func TestListErrorPrefixesOnlyWhenMissing(t *testing.T) {
	assert.Equal(t, "failed to list sprites: internal", listError(errors.New("internal")).Error())
	assert.Equal(t, "failed to list sprites: boom", listError(errors.New("failed to list sprites: boom")).Error())
}

func TestListPipedEmptySaysSoOnTerminalStderr(t *testing.T) {
	api := newSpritesAPI(t)

	e := newEnv(t, newList())
	e.ios.SetStderrTTY(true)
	require.NoError(t, runList(e.ctx, api.session()))
	assert.Empty(t, e.out.String(), "piped output stays one name per line")
	assert.Equal(t, "No sprites found in organization acme\n", e.errOut.String())
}

func TestListPipedEmptyIsSilentWhenStderrIsRedirected(t *testing.T) {
	// 'fly sprites list 2>&1 | xargs ...' must not read the notice as names.
	api := newSpritesAPI(t)

	e := newEnv(t, newList())
	require.NoError(t, runList(e.ctx, api.session()))
	assert.Empty(t, e.out.String())
	assert.Empty(t, e.errOut.String())
}
