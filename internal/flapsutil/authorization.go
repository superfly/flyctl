package flapsutil

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/graphql"
)

func appLabel(name, source string) string {
	if source != "" {
		source = " (" + source + ")"
	}
	return fmt.Sprintf("%q%s", name, source)
}

// WithAppAuthorizationHint describes the command's selection. A deploy may
// also touch other resources, so the refusal alone doesn't identify the cause.
func WithAppAuthorizationHint(ctx context.Context, err error, name, source string) error {
	if name == "" || err == nil {
		return err
	}
	return WithAuthorizationHint(ctx, err, "Selected app "+appLabel(name, source)+".",
		"Check that the token allows this operation on this app.")
}

// CreateApp knows the actual target, including generated and builder names.
func CreateApp(ctx context.Context, req flaps.CreateAppRequest, source string) (*flaps.App, error) {
	app, err := ClientFromContext(ctx).CreateApp(ctx, req)
	if err != nil {
		target := fmt.Sprintf("Creating app %s in organization %q.", appLabel(req.Name, source), req.Org)
		advice := "An app-scoped token cannot create another app."
		if req.AppRoleID != "" {
			// Deploy tokens can have separate permission to create remote builders.
			advice = "Check that the token allows creating this app in this organization."
		}
		err = WithAuthorizationHint(ctx, err, target, advice)
	}

	return app, err
}

// WaitForApp runs after creation succeeded.
func WaitForApp(ctx context.Context, name string) error {
	err := ClientFromContext(ctx).WaitForApp(ctx, name)
	if err == nil {
		return nil
	}
	return WithAuthorizationHint(ctx, err, fmt.Sprintf("Created app %q, but couldn't read its status.", name),
		"Check that the token allows reading this app.")
}

// WithAuthorizationHint adds recovery advice to a bare Machines API refusal.
// Use only caller-visible labels for the target, never internal IDs.
func WithAuthorizationHint(ctx context.Context, err error, target, advice string) error {
	// An expired token also returns 403, with a more specific message.
	var apiErr *flaps.FlapsError
	if !errors.As(err, &apiErr) || apiErr.ResponseStatusCode != http.StatusForbidden || apiErr.Error() != "unauthorized" {
		return err
	}

	return withTokenAdvice(ctx, err, target, advice)
}

// WithCreatedAppLookupHint handles the final GraphQL read for apps create --json.
func WithCreatedAppLookupHint(ctx context.Context, err error, name, source string) error {
	var gqlErr *graphql.GraphQLError
	if !errors.As(err, &gqlErr) || !graphql.IsUnauthorizedError(gqlErr) || gqlErr.Message != "unauthorized" {
		return err
	}

	return withTokenAdvice(ctx, err, "Created app "+appLabel(name, source)+", but couldn't read its details.",
		"Check that the token allows reading this app.")
}

func withTokenAdvice(ctx context.Context, err error, target, advice string) error {
	if flyerr.GetErrorSuggestion(err) != "" {
		return err
	}

	switch source := config.AccessTokenSource(ctx); source {
	case "":
	case "saved login", "token file":
		target += "\nUsing your " + source + "."
	default:
		target += "\n" + source + " overrides your saved login."
	}

	return flyerr.WithSuggestion(err, target+"\n"+advice+"\nAsk an authorized operator for help. https://docs.fly.io/security/tokens/")
}
