package command

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/graphql"
)

// IsLookupNotFound recognizes the refusal from either app/Machine lookup API.
func IsLookupNotFound(err error) bool {
	var gqlErr *graphql.GraphQLError
	return errors.Is(err, flaps.ErrFlapsNotFound) || (errors.As(err, &gqlErr) && graphql.IsNotFoundError(gqlErr))
}

func AppLookupError(ctx context.Context, app string, err error) error {
	if IsLookupNotFound(err) {
		return withTargetSuggestion(ctx, err, app, "fly apps list")
	}
	return err
}

// Only interpolate simple app names into copyable commands.
var simpleAppName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]*$`)

func WithMachineLookupSuggestion(ctx context.Context, app string, err error) error {
	check := "fly apps list"
	if simpleAppName.MatchString(app) {
		check = "fly machine list --app " + app
	}
	return withTargetSuggestion(ctx, err, app, check)
}

func withTargetSuggestion(ctx context.Context, err error, app, check string) error {
	selection := ""
	if app != "" {
		selection = fmt.Sprintf("Selected app %q", app)
		if source := appconfig.NameSourceFromContext(ctx); source != "" && appconfig.NameFromContext(ctx) == app {
			selection += " from " + source
		}
		selection += ". "
	}

	return flyerr.WithSuggestion(err, selection+"Check the target with `"+check+"`. To specify the intended app, pass `--app APP_NAME` to the original command.")
}
