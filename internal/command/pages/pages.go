// Package pages implements `fly pages`, which publishes static sites to Fly
// Pages.
package pages

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/orgs"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flypages"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/requestauth"
	"github.com/superfly/flyctl/internal/uiex"
)

// tokenEnv overrides the Fly login with a Fly Pages token, for development
// against a local control plane (e.g. its dev-org-token). With it set, --org
// is sent as is and the Fly API isn't asked about it.
const tokenEnv = "FLY_PAGES_TOKEN"

func New() *cobra.Command {
	const (
		short = "Publish static sites with Fly Pages"
		long  = `Publish static sites with Fly Pages, which serves them from Fly.io's
edge with no Machines to run. Deploy a directory of files and get a URL;
later deploys upload only what changed.

Start with ` + "`fly pages deploy`" + ` in your site's directory. Sites belong to a
Fly.io organization: pass --org, set FLY_ORG, or pick one when asked.

Fly Pages is a preview: commands and output may change.`
	)

	cmd := command.New("pages", short, long, nil)
	cmd.Hidden = true

	cmd.AddCommand(
		newDeploy(),
		newSites(),
		newRollback(),
		newOpen(),
		newDomains(),
		newAnalytics(),
		newUsage(),
		newLimits(),
		newPrivate(),
		newPublic(),
		newBackend(),
		newRules(),
		newRedirects(),
		newImport(),
	)

	return cmd
}

// requireSession is command.RequireSession, skipped when FLY_PAGES_TOKEN
// supplies the credentials.
func requireSession(ctx context.Context) (context.Context, error) {
	if os.Getenv(tokenEnv) != "" {
		return ctx, nil
	}

	return command.RequireSession(ctx)
}

type (
	clientKey struct{}
	orgKey    struct{}
)

// orgFromContext is the Fly organization pagesClient resolved, or nil when
// FLY_PAGES_TOKEN stands in for a Fly login.
func orgFromContext(ctx context.Context) *uiex.Organization {
	org, _ := ctx.Value(orgKey{}).(*uiex.Organization)

	return org
}

// withClient makes commands use c (tests).
func withClient(ctx context.Context, c *flypages.Client) context.Context {
	return context.WithValue(ctx, clientKey{}, c)
}

// pagesClient returns a client acting as the organization from --org or
// FLY_ORG, or one the user picks, and a context scoped to that organization.
func pagesClient(ctx context.Context) (context.Context, *flypages.Client, error) {
	if c, ok := ctx.Value(clientKey{}).(*flypages.Client); ok {
		return ctx, c, nil
	}

	cfg := config.FromContext(ctx)
	if tok := os.Getenv(tokenEnv); tok != "" {
		c, err := flypages.New(ctx, flypages.Options{
			BaseURL:       cfg.PagesBaseURL,
			Authorization: "Bearer " + tok,
			Org:           flag.GetOrg(ctx),
		})

		return ctx, c, err
	}

	org, err := pickOrg(ctx)
	if err != nil {
		return nil, nil, err
	}
	ctx = requestauth.WithOrganizations(ctx, org.InternalNumericID)
	ctx = context.WithValue(ctx, orgKey{}, org)
	c, err := flypages.New(ctx, flypages.Options{
		BaseURL:       cfg.PagesBaseURL,
		Authorization: "Bearer " + cfg.Tokens.GraphQL(),
		Org:           org.RawSlug,
	})

	return ctx, c, err
}

// pickOrg resolves --org or FLY_ORG, or asks. Unlike
// orgs.OrgFromFlagOrSelect it never takes the first argument as a slug.
func pickOrg(ctx context.Context) (*uiex.Organization, error) {
	if slug := flag.GetOrg(ctx); slug != "" {
		return orgs.OrgFromSlug(ctx, slug)
	}

	return prompt.Org(ctx)
}

// siteName is --name, defaulting to the current directory's name.
func siteName(ctx context.Context) string {
	if n := flag.GetString(ctx, "name"); n != "" {
		return n
	}

	return defaultName()
}

func defaultName() string {
	wd, err := os.Getwd()
	if err != nil {
		return "site"
	}

	return filepath.Base(wd)
}

// findSite resolves --name to a site.
func findSite(ctx context.Context, c *flypages.Client) (*flypages.Site, error) {
	return c.FindSite(ctx, siteName(ctx))
}

func nameFlag() flag.String {
	return flag.String{
		Name:        "name",
		Shorthand:   "n",
		Description: "The site's name (default: the current directory's name)",
	}
}

// commonFlags are on every command that acts on a site or organization.
func commonFlags(cmd *cobra.Command, withName bool) {
	if withName {
		flag.Add(cmd, nameFlag())
	}
	flag.Add(cmd, flag.Org(), flag.JSONOutput())
}

// explain adds a hint to errors the user can act on.
func explain(err error) error {
	var apiErr *flypages.Error
	if !errors.As(err, &apiErr) {
		return err
	}
	switch apiErr.Code {
	case flypages.CodeOrgRequired:
		return prompt.NonInteractiveError(fmt.Sprintf("your token can act for several organizations: pass --org (one of %s)", strings.Join(apiErr.Orgs, ", ")))
	case flypages.CodeUnauthorized:
		return fmt.Errorf("%w\nCheck you're logged in (fly auth whoami) and a member of the organization", err)
	}

	return err
}

func plural(n int) string {
	if n == 1 {
		return ""
	}

	return "s"
}

// orderedKeys lists m's keys: those in first, in that order, then the rest sorted.
func orderedKeys[V any](m map[string]V, first []string) []string {
	out := make([]string, 0, len(m))
	for _, k := range first {
		if _, ok := m[k]; ok {
			out = append(out, k)
		}
	}
	rest := make([]string, 0, len(m))
	for k := range m {
		if !slices.Contains(first, k) {
			rest = append(rest, k)
		}
	}
	slices.Sort(rest)

	return append(out, rest...)
}

func contains(list []string, s string) bool { return slices.Contains(list, s) }
