package deployments

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
)

// The API's messages name its own routes and parameters. These say the same for
// the CLI.
var (
	cliWords = strings.NewReplacer(
		`pass "replace": true`, "pass --replace",
		"with POST /api/v1/apps/:app_name/deployments/launch, or from the dashboard", "from the dashboard",
	)
	// Unlike create, retry can't replace a running deployment.
	cliWordsRetry = strings.NewReplacer(
		`, cancel it, or pass "replace": true`, " or cancel it",
		"with POST /api/v1/apps/:app_name/deployments/launch, or from the dashboard", "from the dashboard",
	)
	// A refused setting comes back as "field: why", by the API's name for it.
	cliWordsSource = strings.NewReplacer(
		"branch: ", "--branch: ",
		"auto_deploy: ", "--auto-deploy: ",
		"config_path: ", "--config-path: ",
		"working_directory: ", "--working-directory: ",
	)
)

// explainRead explains an error from reading the deployment id, or the app's
// list of them when id is empty.
func explainRead(ctx context.Context, err error, id string) error {
	if !isNotFound(err) {
		return explain(err, cliWords)
	}
	if id == "" || !canRead(ctx) {
		return noReadAccess(ctx)
	}

	return noDeployment(ctx, id)
}

// explainSource explains an error from reading the repository settings.
func explainSource(ctx context.Context, err error) error {
	if !isNotFound(err) {
		return explain(err, cliWords)
	}
	if !canRead(ctx) {
		return noReadAccess(ctx)
	}

	appName := appconfig.NameFromContext(ctx)

	return flyerr.Expected(flyerr.GenericErr{
		Err:     fmt.Sprintf("%s isn't linked to a GitHub repository", appName),
		Suggest: fmt.Sprintf("Link one from the dashboard: https://fly.io/apps/%s/deployments", appName),
	})
}

// explainWrite explains an error from changing the deployment id, or the app
// when id is empty. The API's 404 for a token that can read the app but not
// deploy it is the same as for an app or deployment that doesn't exist, so it
// takes a read to tell them apart.
func explainWrite(ctx context.Context, err error, id string) error {
	if !isNotFound(err) {
		if id != "" {
			return explain(err, cliWordsRetry)
		}

		return explain(err, cliWords)
	}
	if !canRead(ctx) {
		return noReadAccess(ctx)
	}

	appName := appconfig.NameFromContext(ctx)
	if id != "" {
		if _, err := uiexutil.ClientFromContext(ctx).GetDeployment(ctx, appName, id, 0); isNotFound(err) {
			return noDeployment(ctx, id)
		}
	}

	return flyerr.Expected(flyerr.GenericErr{
		Err:     fmt.Sprintf("this token can read %s but not deploy it", appName),
		Suggest: fmt.Sprintf("Log in as a member of the app's organization with fly auth login, or use a token from fly tokens create deploy -a %s", appName),
	})
}

// explain words an API error for the CLI. A refused request isn't a flyctl bug,
// so it's an expected outcome; a server error isn't.
func explain(err error, words *strings.Replacer) error {
	var apiErr *uiex.DeploymentsError
	if !errors.As(err, &apiErr) {
		return err
	}

	worded := *apiErr
	worded.Message = words.Replace(apiErr.Message)
	err = &worded
	if apiErr.RetryAfter > 0 {
		err = flyerr.WithSuggestion(err, fmt.Sprintf("Try again in %s.", apiErr.RetryAfter))
	}
	if apiErr.StatusCode < http.StatusInternalServerError {
		err = flyerr.Expected(err)
	}

	return err
}

func isNotFound(err error) bool {
	var apiErr *uiex.DeploymentsError

	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

// canRead reports whether the token can read the app. Any other error than a
// 404 leaves that unknown, and the benefit of the doubt.
func canRead(ctx context.Context) bool {
	_, err := uiexutil.ClientFromContext(ctx).ListDeployments(ctx, appconfig.NameFromContext(ctx), 1, 0)

	return !isNotFound(err)
}

func noReadAccess(ctx context.Context) error {
	return flyerr.Expected(flyerr.GenericErr{
		Err:     fmt.Sprintf("app %s doesn't exist, or this token has no access to it", appconfig.NameFromContext(ctx)),
		Suggest: "Check the app's name with fly apps list, and the account you're logged in to with fly auth whoami",
	})
}

func noDeployment(ctx context.Context, id string) error {
	appName := appconfig.NameFromContext(ctx)
	if id == uiex.LatestDeployment {
		return flyerr.Expected(flyerr.GenericErr{
			Err:     fmt.Sprintf("%s has no GitHub deployments", appName),
			Suggest: fmt.Sprintf("For the releases made with fly deploy, run fly releases -a %s", appName),
		})
	}

	return flyerr.Expected(flyerr.GenericErr{
		Err:     fmt.Sprintf("%s has no GitHub deployment %s", appName, id),
		Suggest: fmt.Sprintf("List them with fly deployments list -a %s", appName),
	})
}
