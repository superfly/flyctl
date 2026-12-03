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
	"github.com/superfly/fly-go/tokens"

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

// tokenFlagEnv builds a command context as newEnv does, and makes args the
// command line that usedAccessTokenShorthand reads.
func tokenFlagEnv(t *testing.T, cmd *cobra.Command, args ...string) *testEnv {
	t.Helper()

	original := commandLineArgs
	t.Cleanup(func() { commandLineArgs = original })

	commandLineArgs = func() []string { return append([]string{"sprites", cmd.Name()}, args...) }

	return newEnv(t, withAccessTokenFlag(cmd), args...)
}

// longToken is the length of a real token, and so is never echoed.
const longToken = "a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0"

func TestRequireSessionExplainsDashTOnCommandsWithTTY(t *testing.T) {
	// exec stops parsing flags at its first argument, so docker-style -t
	// hands --access-token whatever follows it.
	for _, tc := range []struct {
		args  []string
		given string
	}{
		{[]string{"-t", "--", "sh"}, "--"},
		{[]string{"-t", "bash"}, "bash"},
		{[]string{"-t", "/bin/bash"}, "/bin/bash"},
		{[]string{"-ti", "bash"}, "i"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			e := tokenFlagEnv(t, newExec(), tc.args...)

			_, err := requireSession(e.ctx)
			require.ErrorContains(t, err, `-t is short for --access-token, so it took "`+tc.given+`" as a Fly.io token`)
			assert.Equal(t, "For a terminal, use --tty.", flyerr.GetErrorSuggestion(err))
		})
	}
}

func TestRequireSessionNeverEchoesAPossibleCredential(t *testing.T) {
	// A legacy personal token isn't a macaroon. It must not be printed, on
	// exec (which has --tty) or anywhere else.
	for _, tc := range []struct {
		name string
		cmd  *cobra.Command
		args []string
	}{
		{"exec", newExec(), []string{"-t", longToken, "--", "make", "test"}},
		{"list", newList(), []string{"-t", longToken}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := tokenFlagEnv(t, tc.cmd, tc.args...)

			_, err := requireSession(e.ctx)
			require.ErrorContains(t, err, "can't be used by sprites commands")
			assert.NotContains(t, err.Error(), longToken)
			assert.NotContains(t, flyerr.GetErrorSuggestion(err), longToken)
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

func TestUsedAccessTokenShorthand(t *testing.T) {
	original := commandLineArgs
	t.Cleanup(func() { commandLineArgs = original })

	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"sprites", "exec", "-t", "bash"}, true},
		{[]string{"sprites", "exec", "-ti", "bash"}, true},
		{[]string{"sprites", "list", "--access-token", "x"}, false},
		{[]string{"sprites", "list", "--access-token=x"}, false},
		// After "--" the words are the remote command's.
		{[]string{"sprites", "exec", "--access-token=x", "--", "ls", "-t"}, false},
	} {
		commandLineArgs = func() []string { return tc.args }
		assert.Equal(t, tc.want, usedAccessTokenShorthand(), strings.Join(tc.args, " "))
	}
}

func TestRequireSessionDoesNotSuggestTTYWhereThereIsNone(t *testing.T) {
	// 'fly sprites list -t --json' takes "--json" as the token, but list
	// has no --tty to suggest.
	e := tokenFlagEnv(t, newList(), "-t", "--json")

	_, err := requireSession(e.ctx)
	require.ErrorContains(t, err, `took "--json" as a Fly.io token`)
	assert.NotContains(t, flyerr.GetErrorSuggestion(err), "--tty")
}

func TestRequireSessionLongFormIsNotTreatedAsDashT(t *testing.T) {
	// Spelled out, the value was meant as a token: nothing about -t or --tty.
	e := tokenFlagEnv(t, newExec(), "--access-token=mytoken", "--", "ls")

	_, err := requireSession(e.ctx)
	require.ErrorContains(t, err, "the token passed with --access-token can't be used by sprites commands")
	assert.NotContains(t, err.Error(), "(-t)")

	hint := flyerr.GetErrorSuggestion(err)
	assert.NotContains(t, hint, "-t ")
	assert.NotContains(t, hint, "--tty")
	assert.Contains(t, hint, "fly tokens create")
}

func TestRequireSessionExplainsBadAccessToken(t *testing.T) {
	e := tokenFlagEnv(t, newList(), "--access-token", "not-a-token")

	_, err := requireSession(e.ctx)
	require.ErrorContains(t, err, "can't be used by sprites commands")

	hint := flyerr.GetErrorSuggestion(err)
	assert.Contains(t, hint, "fly tokens create")
	assert.Contains(t, hint, "use your 'fly auth login' login")
	assert.NotContains(t, hint, "--tty")
}

func TestRequireSessionExplainsUserToken(t *testing.T) {
	// A real Fly.io user token, just not one sprites can mint from, in the
	// forms tokens are written: bare (even short), or after a scheme.
	for _, value := range []string{"fo1_" + longToken, "fo1_abc", "Bearer fo1_" + longToken, "FlyV1 fo1_abc"} {
		t.Run(value, func(t *testing.T) {
			e := tokenFlagEnv(t, newExec(), "-t", value, "--", "sh")

			_, err := requireSession(e.ctx)
			require.ErrorContains(t, err, "can't be used by sprites commands")

			hint := flyerr.GetErrorSuggestion(err)
			assert.Contains(t, hint, "user token")
			assert.Contains(t, hint, "macaroon")
			assert.NotContains(t, hint, "--tty", "a real token isn't a mistyped --tty")
		})
	}
}

func TestRequireSessionFallbackNamesEnvToken(t *testing.T) {
	// Without --access-token, flyctl falls back to the environment's token,
	// not the login.
	e := tokenFlagEnv(t, newList(), "--access-token", "not-a-token")
	t.Setenv(config.APITokenEnvKey, "fm2_ci")

	_, err := requireSession(e.ctx)
	require.Error(t, err)

	hint := flyerr.GetErrorSuggestion(err)
	assert.Contains(t, hint, "leave out --access-token to use the token in "+config.APITokenEnvKey)
	assert.NotContains(t, hint, "fly auth login")
}

func TestRequireSessionWithSpriteToken(t *testing.T) {
	t.Run("swallowed -t is still explained", func(t *testing.T) {
		e := tokenFlagEnv(t, newExec(), "-t", "bash")
		t.Setenv(tokenEnv, "sprite-token")

		_, err := requireSession(e.ctx)
		require.ErrorContains(t, err, `took "bash" as a Fly.io token`)
		assert.Contains(t, flyerr.GetErrorSuggestion(err), "--tty")
	})

	t.Run("a token is ignored with a warning", func(t *testing.T) {
		e := tokenFlagEnv(t, newList(), "--access-token", longToken)
		t.Setenv(tokenEnv, "sprite-token")

		_, err := requireSession(e.ctx)
		require.NoError(t, err)
		assert.Contains(t, e.errOut.String(), "--access-token is ignored because "+tokenEnv+" is set")
		assert.NotContains(t, e.errOut.String(), longToken)
	})
}

func TestResolveTokenNamesEnvUserToken(t *testing.T) {
	// FLY_API_TOKEN overrides the login, so 'fly auth login' wouldn't help.
	e := newEnv(t, newList())
	t.Setenv(config.APITokenEnvKey, "fo1_"+longToken)
	e.ctx = config.NewContext(e.ctx, &config.Config{Tokens: tokens.Parse("fo1_" + longToken)})

	_, _, err := resolveToken(e.ctx, defaultAPIURL, "acme")
	require.ErrorContains(t, err, "the token in "+config.APITokenEnvKey+" can't be used by sprites commands")
	assert.NotContains(t, err.Error(), longToken)

	hint := flyerr.GetErrorSuggestion(err)
	assert.Contains(t, hint, "user token")
	assert.Contains(t, hint, "unset it")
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

func TestResolveOrgMissingSpriteByCommand(t *testing.T) {
	orgs := []uiex.Organization{
		{Slug: "personal", RawSlug: "alex-123", Personal: true},
		{Slug: "acme", RawSlug: "acme"},
	}

	for _, tc := range []struct {
		name string
		cmd  *cobra.Command
		args []string
		// missing is whether the sprite is reported missing; otherwise only
		// the organization is.
		missing bool
		hint    string
	}{
		// Arguments that are never sprite names don't stand in for one.
		{"exec", newExec(), []string{"ls"}, true, "fly sprites use"},
		{"checkpoint info", newCheckpointInfo(), []string{"v3"}, true, "fly sprites use"},
		{"sessions attach", newSessionsAttach(), []string{"12"}, true, "fly sprites use"},
		{"proxy", newProxy(), []string{"8080"}, true, "fly sprites use"},
		// A sprite name, or a path naming one inline, does.
		{"destroy", newDestroy(), []string{"dev"}, false, ""},
		{"file pull inline", newFilePull(), []string{"dev:/etc/hosts", "."}, false, ""},
		{"file pull", newFilePull(), []string{"/etc/hosts", "."}, true, "<sprite>:<path>"},
		// A lone service name isn't a sprite; a sprite before it is.
		{"services status", newServicesStatus(), []string{"web"}, true, "fly sprites use"},
		{"services status named", newServicesStatus(), []string{"dev", "web"}, false, ""},
		// create needs a name, and can't 'use' a sprite that doesn't exist.
		{"create", newCreate(), nil, true, "fly sprites create <name> --org <org>"},
		{"create named", newCreate(), []string{"dev"}, false, ""},
		// api works without a sprite.
		{"api", newAPI(), []string{"/v1/sprites"}, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, tc.cmd, tc.args...)

			_, err := resolveOrg(withOrgs(e.ctx, orgs...))
			if !tc.missing {
				require.ErrorContains(t, err, "no organization specified")
				return
			}

			require.ErrorIs(t, err, errNoSprite)
			assert.Contains(t, flyerr.GetErrorSuggestion(err), tc.hint)

			if tc.name == "create" {
				assert.NotContains(t, flyerr.GetErrorSuggestion(err), "fly sprites use")
			}
		})
	}
}
