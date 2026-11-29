package cli

import (
	"errors"
	"fmt"
	"os"
	"testing"

	genq "github.com/Khan/genqlient/graphql"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/graphql"

	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag/flagnames"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/uiex"
)

func TestTokenRejected(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"flaps 401", fmt.Errorf("failed to list VMs: %w", &flaps.FlapsError{OriginalError: errors.New("Authenticate: token validation error"), ResponseStatusCode: 401}), true},
		{"api error 401", &fly.ApiError{Message: "401 Unauthorized", Status: 401}, true},
		{"genqlient 401", &genq.HTTPError{StatusCode: 401}, true},
		{"graphql UNAUTHORIZED", fmt.Errorf("failed to get app: %w", &graphql.GraphQLError{Message: "You must be authenticated to view this.", Extensions: graphql.GraphQLErrorExtensions{Code: "UNAUTHORIZED"}}), true},
		{"uiex 401", uiex.WithStatus(401, errors.New(`failed to list organizations (status 401): {"message":"Unauthorized"}`)), true},
		{"graphql client 401", errors.New("failed to run get_app: server returned a non-200 status code: 401"), true},

		{"flaps 403", &flaps.FlapsError{OriginalError: errors.New("forbidden"), ResponseStatusCode: 403}, false},
		{"uiex 404", uiex.WithStatus(404, errors.New("org not found")), false},
		{"graphql NOT_FOUND", &graphql.GraphQLError{Message: `Could not find App "x"`, Extensions: graphql.GraphQLErrorExtensions{Code: "NOT_FOUND"}}, false},
		{"graphql client 4010", errors.New("server returned a non-200 status code: 4010"), false},
		{"plain error mentioning 401", errors.New("port 401 is already in use"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tokenRejected(tc.err))
		})
	}
}

// unsetenv clears key for the rest of the test and restores it afterwards.
func unsetenv(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	os.Unsetenv(key)
}

func TestTokenSource(t *testing.T) {
	cmdWithFlag := func(set bool) *cobra.Command {
		cmd := &cobra.Command{}
		cmd.Flags().StringP(flagnames.AccessToken, "t", "", "")
		if set {
			_ = cmd.Flags().Set(flagnames.AccessToken, "x")
		}

		return cmd
	}

	for _, tc := range []struct {
		name      string
		flag      bool
		accessTok *string
		apiTok    *string
		want      string
	}{
		{"saved login", false, nil, nil, "saved"},
		{"FLY_API_TOKEN", false, nil, ptr("t"), config.APITokenEnvKey},
		{"FLY_ACCESS_TOKEN wins", false, ptr("t"), ptr("t"), config.AccessTokenEnvKey},
		{"empty FLY_ACCESS_TOKEN hides FLY_API_TOKEN", false, ptr(""), ptr("t"), "saved"},
		{"flag wins", true, ptr("t"), ptr("t"), "flag"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for key, val := range map[string]*string{config.AccessTokenEnvKey: tc.accessTok, config.APITokenEnvKey: tc.apiTok} {
				if val == nil {
					unsetenv(t, key)
				} else {
					t.Setenv(key, *val)
				}
			}

			assert.Equal(t, tc.want, tokenSource(cmdWithFlag(tc.flag)))
		})
	}
}

func ptr(s string) *string { return &s }

func TestRejectedTokenHint(t *testing.T) {
	unsetenv(t, config.AccessTokenEnvKey)
	t.Setenv(config.APITokenEnvKey, "secret-token-value")
	rejected := &flaps.FlapsError{OriginalError: errors.New("Authenticate: token validation error"), ResponseStatusCode: 401}

	got := flyerr.GetErrorSuggestion(withRejectedTokenHint(nil, rejected))
	assert.Equal(t, "Fly.io rejected the token in FLY_API_TOKEN: it may be expired, revoked or mistyped. Create a new one on a logged-in machine with `fly tokens create deploy` (one app) or `fly tokens create org`, and set FLY_API_TOKEN to it.", got)
	assert.NotContains(t, got, "secret-token-value")

	unsetenv(t, config.APITokenEnvKey)
	assert.Contains(t, flyerr.GetErrorSuggestion(withRejectedTokenHint(nil, rejected)), "Fly.io rejected your saved login token. Run `fly auth login`")

	// A suggestion that's already there, like the no-token one, is kept.
	withSuggestion := flyerr.WithSuggestion(rejected, "existing")
	assert.Equal(t, "existing", flyerr.GetErrorSuggestion(withRejectedTokenHint(nil, withSuggestion)))

	// Not a 401: nothing added.
	forbidden := &flaps.FlapsError{OriginalError: errors.New("forbidden"), ResponseStatusCode: 403}
	assert.Empty(t, flyerr.GetErrorSuggestion(withRejectedTokenHint(nil, forbidden)))
}
