package tokens

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/orgs"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

func newList() *cobra.Command {
	const (
		short = "List API tokens for an app or organization"
		long  = `List the limited API tokens for an app or an organization, with their
IDs, names, creators, expiry and revocation times.

By default, it lists tokens for the app from ` + "`--app`" + `, ` + "`FLY_APP`" + ` or fly.toml.
Pass ` + "`--org`" + ` or ` + "`--scope org`" + ` to list an organization's tokens instead. With
` + "`--scope org`" + ` and no ` + "`--org`" + `, the organization comes from ` + "`FLY_ORG`" + ` or a
slug passed as an argument, in that order; with neither, you pick one from a
list in a terminal.

` + "`--app`" + `, ` + "`--config`" + ` and ` + "`--scope app`" + ` always list the app's tokens, even
with ` + "`--org`" + `, which must then be the app's organization.

Use the IDs with ` + "`fly tokens revoke`" + `. With ` + "`--json`" + `, it prints the same
fields as a JSON array.`
		usage = "list"
	)

	cmd := command.New(usage, short, long, runList,
		command.RequireSession,
		command.LoadAppNameIfPresent,
	)

	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.String{
			Name:        "scope",
			Shorthand:   "s",
			Description: "either 'app' or 'org'",
			Default:     "",
		},
		flag.Org(),
		flag.JSONOutput(),
	)

	cmd.Aliases = []string{"ls"}

	return cmd
}

func runList(ctx context.Context) (err error) {
	apiClient := flyutil.ClientFromContext(ctx)
	out := iostreams.FromContext(ctx).Out
	var (
		title  string
		tokens []fly.LimitedAccessToken
	)

	// Determine scope based on flags passed
	scope := flag.GetString(ctx, "scope")
	appFlag := flag.GetString(ctx, "app")
	configFlag := flag.GetString(ctx, "config")
	orgFlag := flag.GetString(ctx, "org")
	scope, err = determineScope(scope, appFlag, orgFlag, configFlag)
	if err != nil {
		return fmt.Errorf("failed retrieving scope: %w", err)
	}

	// Apply scope to filter list of tokens to display
	switch scope {
	case "app":
		appName := appconfig.NameFromContext(ctx)
		if appName == "" {
			return command.ErrRequireAppName
		}
		// --org passed must match the selected app's org
		if orgFlag != "" {
			// Get app details, so we can identify its organization slug
			app, err := flapsutil.ClientFromContext(ctx).GetApp(ctx, appName)
			if err != nil {
				return fmt.Errorf("failed retrieving app %s: %w", appName, err)
			}

			// Get organization details, so we can get its slug
			org, err := orgs.OrgFromEnvVarOrFirstArgOrSelect(ctx)
			if err != nil {
				return fmt.Errorf("failed retrieving org %w", err)
			}

			// Throw an error if app's org slug does not match --org slug.
			// Flaps reports the raw org slug, while the selected org may carry
			// the "personal" alias.
			if app.Organization.Slug != org.RawSlug && app.Organization.Slug != org.Slug {
				return fmt.Errorf("failed to retrieve tokens, selected application \"%s\" does not belong to selected organization \"%s\"", appName, org.Slug)
			}
		}
		tokens, err = apiClient.GetAppLimitedAccessTokens(ctx, appName)
		if err != nil {
			return fmt.Errorf("failed retrieving tokens for app %s: %w", appName, err)
		}

		title = "Tokens for app \"" + appName + "\":"

	case "org":
		org, err := orgs.OrgFromEnvVarOrFirstArgOrSelect(ctx)
		if err != nil {
			return fmt.Errorf("failed retrieving org %w", err)
		}

		tokens, err = apiClient.GetOrgLimitedAccessTokens(ctx, org.Slug)
		if err != nil {
			return fmt.Errorf("failed retrieving tokens for org %s: %w", org.Slug, err)
		}

		title = "Tokens for organization \"" + org.Slug + "\":"
	}

	if config.FromContext(ctx).JSONOutput {
		listed := make([]listedToken, 0, len(tokens))
		for _, token := range tokens {
			listed = append(listed, listedToken{
				ID:        token.Id,
				Name:      token.Name,
				CreatedBy: token.User.Email,
				ExpiresAt: token.ExpiresAt,
				RevokedAt: token.RevokedAt,
			})
		}

		return render.JSON(out, listed)
	}

	rows := make([][]string, 0, len(tokens))
	for _, token := range tokens {
		rows = append(rows, []string{token.Id, token.Name, token.User.Email, token.ExpiresAt.String(), revokedAtToString(token.RevokedAt)})
	}

	fmt.Fprintln(out, title)
	_ = render.Table(out, "", rows, "ID", "Name", "Created By", "Expires At", "Revoked At")

	return nil
}

// listedToken is a token as fly tokens list --json prints it. It leaves out
// the token itself.
type listedToken struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	CreatedBy string     `json:"created_by"`
	ExpiresAt time.Time  `json:"expires_at"`
	RevokedAt *time.Time `json:"revoked_at"`
}

func revokedAtToString(time *time.Time) string {
	if time != nil {
		return time.String()
	}

	return ""
}

func determineScope(scopeStr string, appFlagStr string, orgFlagStr string, configFlagStr string) (scope string, err error) {
	// app scope is given highest priority, as it is more granular than org, identified by --app|--config|--scope=app
	// org scope is only used when specified by --org|--scope=org withought any app scope indicator
	// If scope is neither app nor org, but provided by the user, throw an error; there are only two scopes: app|org
	// the default scope, when all else fails, is app scope
	if appFlagStr != "" || configFlagStr != "" || scopeStr == "app" {
		return "app", nil
	} else if orgFlagStr != "" || scopeStr == "org" {
		return "org", nil
	} else if scopeStr != "" && scopeStr != "app" && scopeStr != "org" {
		return "", fmt.Errorf("Please provide a valid scope: \"app\" or \"org\".")
	} else {
		return "app", nil
	}
}
