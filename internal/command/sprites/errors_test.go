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

func TestRequireSessionExplainsDashTAsAccessToken(t *testing.T) {
	// 'fly sprites exec -t -- sh' sets --access-token to "--".
	e := newEnv(t, withAccessTokenFlag(newExec()), "-t", "--", "sh")

	_, err := requireSession(e.ctx)
	require.ErrorContains(t, err, "the token passed with --access-token (-t) is not a Fly.io token")
	assert.Contains(t, flyerr.GetErrorSuggestion(err), `took "--" as the token`)
	assert.Contains(t, flyerr.GetErrorSuggestion(err), "--tty")
}

func TestRequireSessionExplainsBadAccessToken(t *testing.T) {
	e := newEnv(t, withAccessTokenFlag(newList()), "--access-token", "not-a-token")

	_, err := requireSession(e.ctx)
	require.ErrorContains(t, err, "is not a Fly.io token")
	assert.NotContains(t, flyerr.GetErrorSuggestion(err), "--tty", "a value that isn't flag-like says nothing about --tty")
	assert.Contains(t, flyerr.GetErrorSuggestion(err), "fly tokens create")
}

func TestNewSessionSuggestsOrgCheckOnUnauthorizedMint(t *testing.T) {
	e := newEnv(t, newList(), "--org", "typo-org")

	original := createToken
	t.Cleanup(func() { createToken = original })

	createToken = func(context.Context, string, string, string) (string, error) {
		return "", errors.New("unauthorized (status 401)")
	}

	_, err := newSession(e.ctx)
	require.ErrorContains(t, err, "failed to get a Sprites token for organization typo-org")
	assert.Contains(t, flyerr.GetErrorSuggestion(err), "fly orgs list")
	assert.Contains(t, flyerr.GetErrorSuggestion(err), "typo-org")
}

func TestNewSessionMintFailureOtherThanUnauthorizedHasNoOrgHint(t *testing.T) {
	e := newEnv(t, newList(), "--org", "acme")

	original := createToken
	t.Cleanup(func() { createToken = original })

	createToken = func(context.Context, string, string, string) (string, error) {
		return "", errors.New("server error (status 500)")
	}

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

	// list acts on an organization, not a sprite.
	e = newEnv(t, newList())
	_, err = resolveOrg(withOrgs(e.ctx, orgs...))
	require.ErrorContains(t, err, "no organization specified")
}

func TestListErrorIsNotDoubled(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"authentication failed"}`, http.StatusUnauthorized)
	})

	e := newEnv(t, newList())
	err := runList(e.ctx, testSession(api))
	require.Error(t, err)
	assert.LessOrEqual(t, strings.Count(err.Error(), "failed to list sprites"), 1, err.Error())
}

func TestListPipedEmptySaysSoOnStderr(t *testing.T) {
	api := newSpritesAPI(t)

	e := newEnv(t, newList())
	require.NoError(t, runList(e.ctx, api.session()))
	assert.Empty(t, e.out.String(), "piped output stays one name per line")
	assert.Equal(t, "No sprites found in organization acme\n", e.errOut.String())
}
