package cli

import (
	"errors"
	"net/http"
	"os"
	"regexp"

	genq "github.com/Khan/genqlient/graphql"
	"github.com/spf13/cobra"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/graphql"

	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag/flagnames"
	"github.com/superfly/flyctl/internal/flyerr"
)

// withRejectedTokenHint explains a 401: Fly.io had a token and refused it.
// The raw errors ("Authenticate: token validation error", "You must be
// authenticated to view this.", "(status 401): {"message":"Unauthorized"}")
// don't say which token was used or how to get a working one, and the fix
// differs: a CI token needs replacing, a saved login needs `fly auth login`.
//
// Only 401s count. A 403 means the token works but isn't allowed to do this,
// and logging in again won't help. Errors that already carry a suggestion,
// such as the no-token and expired-session errors, keep it.
func withRejectedTokenHint(cmd *cobra.Command, err error) error {
	if err == nil || flyerr.GetErrorSuggestion(err) != "" || !tokenRejected(err) {
		return err
	}

	return flyerr.WithSuggestion(err, rejectedTokenHint(tokenSource(cmd)))
}

const createTokenHint = "Create a new one on a logged-in machine with `fly tokens create deploy` (one app) or `fly tokens create org`"

func rejectedTokenHint(source string) string {
	switch source {
	case "flag":
		return "Fly.io rejected the token passed with --access-token: it may be expired, revoked or mistyped. " + createTokenHint + "."
	case config.AccessTokenEnvKey, config.APITokenEnvKey:
		hint := "Fly.io rejected the token in " + source + ": it may be expired, revoked or mistyped. " + createTokenHint + ", and set " + source + " to it."
		if source == config.AccessTokenEnvKey && os.Getenv(config.APITokenEnvKey) != "" {
			hint += " FLY_ACCESS_TOKEN takes precedence over FLY_API_TOKEN."
		}

		return hint
	default:
		return "Fly.io rejected your saved login token. Run `fly auth login` to log in again. For CI or other non-interactive runs, set FLY_API_TOKEN to a token from `fly tokens create deploy`."
	}
}

// tokenSource names where the token came from, in the order config applies
// them: the --access-token flag, then FLY_ACCESS_TOKEN, then FLY_API_TOKEN,
// then the saved login. An exported but empty FLY_ACCESS_TOKEN hides
// FLY_API_TOKEN, so the saved login is used. It never reads the token itself.
func tokenSource(cmd *cobra.Command) string {
	if cmd != nil {
		if f := cmd.Flags().Lookup(flagnames.AccessToken); f != nil && f.Changed {
			return "flag"
		}
	}

	for _, key := range []string{config.AccessTokenEnvKey, config.APITokenEnvKey} {
		if v, ok := os.LookupEnv(key); ok {
			if v != "" {
				return key
			}

			break
		}
	}

	return "saved"
}

// The GraphQL client flyctl uses for hand-written queries reports a failed
// HTTP status only in its message.
var graphqlUnauthorizedStatus = regexp.MustCompile(`server returned a non-200 status code: 401\b`)

// tokenRejected reports whether a Fly.io API answered 401, or GraphQL's
// equivalent: a 200 whose error has code UNAUTHORIZED. With a valid token,
// an app the token can't see is NOT_FOUND, so UNAUTHORIZED means the token
// itself was refused.
func tokenRejected(err error) bool {
	var flapsErr *flaps.FlapsError
	if errors.As(err, &flapsErr) && flapsErr.ResponseStatusCode == http.StatusUnauthorized {
		return true
	}

	var apiErr *fly.ApiError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusUnauthorized {
		return true
	}

	var httpErr *genq.HTTPError
	if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusUnauthorized {
		return true
	}

	var gqlErr *graphql.GraphQLError
	if errors.As(err, &gqlErr) {
		switch gqlErr.Extensions.Code {
		case "UNAUTHORIZED", "UNAUTHENTICATED":
			return true
		}
	}

	// uiex and any other client that reports its status.
	var withStatus interface{ HTTPStatus() int }
	if errors.As(err, &withStatus) && withStatus.HTTPStatus() == http.StatusUnauthorized {
		return true
	}

	return graphqlUnauthorizedStatus.MatchString(err.Error())
}
