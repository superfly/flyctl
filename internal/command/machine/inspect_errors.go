package machine

import (
	"errors"
	"fmt"

	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
)

// accessError explains a 401 or 403 from the Machines API on the commands
// that read or change a Machine's processes, versions or metadata. A token
// scoped to other apps or features is the usual cause. Other errors are
// returned as they are.
func accessError(err error, appName, action, tokenHint string) error {
	if !flapsutil.IsAuthorizationError(err) {
		return err
	}

	return flyerr.WithSuggestion(
		fmt.Errorf("your token can't %s in app %s: %w", action, appName, err),
		tokenHint,
	)
}

const (
	readTokenHint = "Log in with `fly auth login`, or use a token that can read the app, " +
		"such as one from `fly tokens create readonly` or `fly tokens create deploy`."
	writeTokenHint = "Log in with `fly auth login`, or use a token that can change the app's " +
		"Machines, such as one from `fly tokens create deploy`."
)

// apiStatus returns the HTTP status of a Machines API error, or 0.
func apiStatus(err error) int {
	var apiErr *flaps.FlapsError
	if errors.As(err, &apiErr) {
		return apiErr.ResponseStatusCode
	}

	return 0
}

func isNotFound(err error) bool {
	return errors.Is(err, flaps.ErrFlapsNotFound)
}
