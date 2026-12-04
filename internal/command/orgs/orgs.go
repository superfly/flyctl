package orgs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"

	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagnames"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/sort"
)

// TODO: deprecate & remove
func New() *cobra.Command {
	const (
		long = `Manage Fly.io organizations: list, show, create and delete them, invite
or remove members, change members' roles, and manage pending invitations.
Every app belongs to an organization.

Start with ` + "`fly orgs list`" + ` to see your organizations' slugs, then
` + "`fly orgs show`" + ` for details and members.`
		short = "Manage Fly.io organizations"
	)

	// TODO: list should also accept the --org param

	orgs := command.New("orgs", short, long, nil)

	orgs.AddCommand(
		newList(),
		newShow(),
		newInvite(),
		newRemove(),
		newMembers(),
		newInvitations(),
		newCreate(),
		newDelete(),
		newReplaySources(),
		newCrossNetworkReplays(),
	)

	return orgs
}

// emailFromArgsOrPrompt returns the email argument. The email is the second
// argument when the organization slug was given positionally, and the first
// otherwise (when the organization came from FLY_ORG or was selected).
func emailFromArgsOrPrompt(ctx context.Context, slugIsPositional bool) (email string, err error) {
	idx := 0
	if slugIsPositional {
		idx = 1
	}

	if args := flag.Args(ctx); len(args) > idx {
		return args[idx], nil
	}

	const msg = "Enter User Email:"

	if err = prompt.String(ctx, &email, msg, "", true); prompt.IsNonInteractive(err) {
		err = prompt.NonInteractiveError("email argument must be specified when not running interactively")
	}

	return
}

// orgAndEmailFromArgs resolves the organization and the member email for
// commands shaped like `[slug] [email]`. With FLY_ORG set, the email may come
// first; a slug argument that names a different organization than FLY_ORG is
// an error, rather than silently acting on one of them or being taken as the
// email. Without FLY_ORG, a lone email argument leaves the organization to be
// selected rather than treating the email as a slug.
func orgAndEmailFromArgs(ctx context.Context, filters ...Filter) (*uiex.Organization, string, error) {
	args := flag.Args(ctx)
	envOrg := flag.GetOrg(ctx)

	// Without FLY_ORG, a lone email leaves the organization unspecified;
	// otherwise the first argument is the slug. With FLY_ORG, the first
	// argument is still a slug when there are two, or when a lone argument
	// isn't an email. Check this before looking FLY_ORG up, so a conflict
	// is reported as one even when FLY_ORG doesn't resolve.
	var org *uiex.Organization
	slugIsPositional := envOrg == ""
	if slugIsPositional {
		switch {
		case len(args) == 1 && strings.Contains(args[0], "@"):
			slugIsPositional = false
		case len(args) > 1 && strings.Contains(args[0], "@"):
			return nil, "", fmt.Errorf("%q looks like an email; pass the organization slug before the email, or set FLY_ORG and pass only the email", args[0])
		}
	} else if len(args) > 1 || (len(args) == 1 && !strings.Contains(args[0], "@")) {
		if strings.Contains(args[0], "@") {
			return nil, "", fmt.Errorf("FLY_ORG is set to %q, so pass only the email, or unset FLY_ORG and pass the organization slug before the email", envOrg)
		}

		var same bool
		var err error
		if org, same, err = sameOrg(ctx, args[0], envOrg); err != nil {
			return nil, "", err
		}

		switch {
		case same:
			slugIsPositional = true
		case len(args) == 1:
			return nil, "", fmt.Errorf("argument %q is neither an email nor the FLY_ORG organization %q; pass the email, or unset FLY_ORG to name another organization", args[0], envOrg)
		default:
			return nil, "", fmt.Errorf("organization argument %q conflicts with FLY_ORG %q; pass only the email, or unset FLY_ORG", args[0], envOrg)
		}
	}

	if org == nil {
		var slug string
		var err error
		switch {
		case envOrg != "":
			slug = envOrg
		case slugIsPositional && len(args) > 0:
			slug = args[0]
		default:
			slug, err = selectOrgSlug(ctx, slugBeforeEmailHint, filters...)
		}
		if err != nil {
			return nil, "", err
		}

		if org, err = OrgFromSlug(ctx, slug); err != nil {
			return nil, "", err
		}
	}

	email, err := emailFromArgsOrPrompt(ctx, slugIsPositional)
	if err != nil {
		return nil, "", err
	}

	return org, email, nil
}

// sameOrg reports whether slug and envOrg name the same organization, and
// returns the FLY_ORG organization when it had to look it up. Slugs that
// differ only in case match without an API call; otherwise both are looked
// up, so the personal alias matches the personal organization's slug either
// way round. An organization the API doesn't find counts as a different one,
// so the caller reports the conflict; any other lookup failure is returned.
func sameOrg(ctx context.Context, slug, envOrg string) (*uiex.Organization, bool, error) {
	if strings.EqualFold(slug, envOrg) {
		return nil, true, nil
	}

	envOrgObj, err := OrgFromSlug(ctx, envOrg)
	if errors.Is(err, uiex.ErrOrganizationNotFound) {
		return nil, false, nil
	} else if err != nil {
		return nil, false, err
	}

	slugOrg, err := OrgFromSlug(ctx, slug)
	if errors.Is(err, uiex.ErrOrganizationNotFound) {
		return nil, false, nil
	} else if err != nil {
		return nil, false, err
	}

	return envOrgObj, slugOrg.ID == envOrgObj.ID, nil
}

// maxOrgsInHint caps how many organization slugs orgRequiredError lists.
const maxOrgsInHint = 10

// orgHint returns how, or the default hint for naming an organization when how
// is empty.
func orgHint(ctx context.Context, how string) string {
	if how != "" {
		return how
	}
	if flag.FromContext(ctx).Lookup(flagnames.Org) != nil {
		return "pass its slug with --org or set FLY_ORG"
	}

	return "pass its slug as an argument"
}

// slugBeforeEmailHint tells non-interactive callers of `[slug] [email]`
// commands where the slug goes.
const slugBeforeEmailHint = "pass its slug before the email, or set FLY_ORG"

// orgRequiredError says how to name the organization without a terminal, and
// lists the user's organizations, so a caller such as a coding agent can retry
// with the right one instead of guessing what "slug" means. how overrides the
// default hint; pass "" to keep it.
func orgRequiredError(ctx context.Context, orgs []uiex.Organization, how string) error {
	how = orgHint(ctx, how)

	var yours string
	if len(orgs) > 0 {
		slugs := make([]string, 0, min(len(orgs), maxOrgsInHint))
		for _, org := range orgs[:min(len(orgs), maxOrgsInHint)] {
			slugs = append(slugs, org.Slug)
		}

		yours = " (yours: " + strings.Join(slugs, ", ")
		if len(orgs) > maxOrgsInHint {
			yours += fmt.Sprintf(", and %d more; see `fly orgs list`", len(orgs)-maxOrgsInHint)
		}
		yours += ")"
	}

	return prompt.NonInteractiveError("an organization is required when not running interactively: " + how + yours)
}

// Filter narrows the organizations offered when prompting for one.
type Filter int

const (
	// AdminOnly limits the choice to organizations the user administers.
	AdminOnly Filter = iota
)

// selectOrgPrompt asks the user to pick an organization. Tests replace it to answer.
var selectOrgPrompt = prompt.SelectOrg

func selectOrgSlug(ctx context.Context, how string, filters ...Filter) (slug string, err error) {
	adminOnly := slices.Contains(filters, AdminOnly)

	var orgs []uiex.Organization
	if orgs, err = uiexutil.ClientFromContext(ctx).ListOrganizations(ctx, adminOnly); err != nil {
		if !iostreams.FromContext(ctx).IsInteractive() {
			// The list only makes the error more helpful.
			err = orgRequiredError(ctx, nil, how)
		}

		return
	}
	if len(orgs) == 0 && adminOnly && iostreams.FromContext(ctx).IsInteractive() {
		// An empty picker fails with a confusing prompt error. The list can
		// be empty for some tokens even when a slug would work, so keep the
		// hint. Without a terminal, orgRequiredError below already gives it.
		err = errors.New("found no organizations you administer to pick from: " + orgHint(ctx, how))

		return
	}
	sort.OrganizationsByTypeAndName(orgs)

	var org *uiex.Organization
	if org, err = selectOrgPrompt(ctx, orgs); prompt.IsNonInteractive(err) {
		err = orgRequiredError(ctx, orgs, how)
	} else if err == nil {
		slug = org.Slug
	}

	return
}

func slugFromArgOrSelect(ctx context.Context, orgSlug string, filters ...Filter) (slug string, err error) {
	if orgSlug != "" {
		return orgSlug, nil
	}

	if args := flag.Args(ctx); len(args) > 0 {
		return args[0], nil
	}

	return selectOrgSlug(ctx, "", filters...)
}

func OrgFromEnvVarOrFirstArgOrSelect(ctx context.Context, filters ...Filter) (*uiex.Organization, error) {
	slug := flag.GetOrg(ctx)
	if slug == "" {
		var err error
		slug, err = slugFromArgOrSelect(ctx, slug, filters...)
		if err != nil {
			return nil, err
		}
	}

	return OrgFromSlug(ctx, slug)
}

func OrgFromFlagOrSelect(ctx context.Context, filters ...Filter) (*uiex.Organization, error) {
	slug, err := slugFromArgOrSelect(ctx, flag.GetOrg(ctx), filters...)
	if err != nil {
		return nil, err
	}

	return OrgFromSlug(ctx, slug)
}

func OrgFromSlug(ctx context.Context, slug string) (*uiex.Organization, error) {
	org, err := uiexutil.ClientFromContext(ctx).GetOrganization(ctx, slug)
	if err != nil {
		return nil, fmt.Errorf("failed retrieving organization with slug %s: %w", slug, err)
	}

	return org, nil
}

func printOrg(w io.Writer, org *uiex.Organization, headers bool) {
	if headers {
		fmt.Fprintln(w, "Name\tSlug\tType")
		fmt.Fprintln(w, "----\t----\t----")
	}

	orgType := "SHARED"
	if org.Personal {
		orgType = "PERSONAL"
	}

	fmt.Fprintf(w, "%s\t%s\t%s\n", org.Name, org.Slug, orgType)
}
