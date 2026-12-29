package orgs

import (
	"context"
	"errors"
	"fmt"
	"strings"

	genq "github.com/Khan/genqlient/graphql"
	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/gql"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

func newMembers() *cobra.Command {
	const (
		long = `Manage the members of an organization. To see the members and their
roles, run ` + "`fly orgs show`" + `; to add or remove them, use ` + "`fly orgs invite`" + ` and
` + "`fly orgs remove`" + `.`
		short = "Manage organization members"
	)

	cmd := command.New("members", short, long, nil)

	cmd.AddCommand(newMembersUpdate())

	return cmd
}

func newMembersUpdate() *cobra.Command {
	const (
		long = `Change a member's role, or whether they get the organization's email
alerts. The member is identified by email and must already belong to the
organization. Admins can manage members, billing and the organization itself;
members can't.

Pass the organization slug and the email address as arguments. If ` + "`FLY_ORG`" + `
is set, pass only the email; a slug that names a different organization is
an error. With neither, you pick from the organizations you administer in a
terminal, and with no email you're prompted for one.

Making someone an admin, or taking admin away from yourself, asks for
confirmation; pass ` + "`--yes`" + ` to skip it, which is required without a
terminal. The command refuses to demote the organization's last admin.`
		short = "Change a member's role or email alerts"
		usage = "update [slug] [email]"
	)

	cmd := command.New(usage, short, long, runMembersUpdate,
		command.RequireSession)

	cmd.Args = cobra.MaximumNArgs(2)
	cmd.Example = `  # Make a member an admin
  fly orgs members update my-org bob@example.com --role admin

  # Turn off email alerts for a member, without changing their role
  fly orgs members update my-org bob@example.com --alerts off --json`

	flag.Add(cmd,
		flag.String{
			Name:        "role",
			Description: "The member's new role: admin or member",
		},
		flag.String{
			Name:        "alerts",
			Description: "Whether the member gets the organization's email alerts: on or off",
		},
		flag.Yes(),
		flag.JSONOutput(),
	)

	return cmd
}

// memberUpdate is the result of `fly orgs members update`, as printed by --json.
type memberUpdate struct {
	Organization string `json:"organization"`
	Email        string `json:"email"`
	Role         string `json:"role"`
	Alerts       string `json:"alerts"`
	Changed      bool   `json:"changed"`
}

func runMembersUpdate(ctx context.Context) error {
	// Check the flags before any API call, so a typo fails fast.
	newRole, err := parseRole(flag.GetString(ctx, "role"))
	if err != nil {
		return err
	}
	newAlerts, err := parseAlerts(flag.GetString(ctx, "alerts"))
	if err != nil {
		return err
	}
	if newRole == "" && newAlerts == "" {
		return errors.New("nothing to change: pass --role admin|member, --alerts on|off, or both")
	}

	selectedOrg, email, err := orgAndEmailFromArgs(ctx, AdminOnly)
	if err != nil {
		return err
	}

	client := flyutil.ClientFromContext(ctx).GenqClient()

	orgID, orgSlug, members, viewer, err := organizationMembers(ctx, client, selectedOrg.Slug)
	if err != nil {
		return fmt.Errorf("failed looking up the members of %s: %w", selectedOrg.Slug, err)
	}

	admins := 0
	for _, m := range members {
		if m.Role == gql.OrganizationMemberRoleAdmin {
			admins++
		}
	}
	target, err := findMember(members, email, orgSlug)
	if err != nil {
		return fmt.Errorf("%w; see the members with `fly orgs show %s`", err, orgSlug)
	}

	role := target.Role
	if newRole != "" {
		role = newRole
	}
	alerts := target.Alerts
	if newAlerts != "" {
		alerts = newAlerts
	}

	result := memberUpdate{
		Organization: orgSlug,
		Email:        target.Email,
		Role:         roleName(role),
		Alerts:       alertsName(alerts),
		Changed:      role != target.Role || alerts != target.Alerts,
	}

	if result.Changed {
		demoting := target.Role == gql.OrganizationMemberRoleAdmin && role == gql.OrganizationMemberRoleMember
		if demoting && admins <= 1 {
			return fmt.Errorf("%s is the only admin of %s; make another member an admin first", target.Email, orgSlug)
		}

		var question string
		switch {
		case demoting && (viewer == "" || equalFoldASCII(target.Email, viewer)):
			// A token that isn't a user's has no email to compare, so it
			// might be the caller's own: ask, as for demoting yourself.
			question = fmt.Sprintf("Remove admin from %s in %s? If this is you, you can't undo it yourself.", target.Email, orgSlug)
		case target.Role == gql.OrganizationMemberRoleMember && role == gql.OrganizationMemberRoleAdmin:
			question = fmt.Sprintf("Make %s an admin of %s? Admins can manage members, billing and the organization.", target.Email, orgSlug)
		}
		if question != "" {
			if err := confirmMemberUpdate(ctx, question); err != nil {
				return err
			}
		}

		_ = `# @genqlient
		mutation UpdateOrganizationMembership($organizationId: ID!, $userId: ID!, $role: OrganizationMemberRole!, $alertsEnabled: OrganizationAlertsEnabled!) {
			updateOrganizationMembership(input: {organizationId: $organizationId, userId: $userId, role: $role, alertsEnabled: $alertsEnabled}) {
				organization {
					id
				}
			}
		}
		`
		if _, err := gql.UpdateOrganizationMembership(ctx, client, orgID, target.ID, role, alerts); err != nil {
			return fmt.Errorf("failed updating %s in %s: %w", target.Email, orgSlug, err)
		}
	}

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, result)
	}

	if !result.Changed {
		fmt.Fprintf(io.Out, "%s is already %s in %s with email alerts %s; nothing changed\n", result.Email, withArticle(result.Role), result.Organization, result.Alerts)

		return nil
	}

	fmt.Fprintf(io.Out, "%s is now %s in %s, with email alerts %s\n", result.Email, withArticle(result.Role), result.Organization, result.Alerts)

	return nil
}

// membersPageSize is how many members each request asks for.
const membersPageSize = 100

// orgMember is one member of an organization.
type orgMember struct {
	ID     string
	Email  string
	Role   gql.OrganizationMemberRole
	Alerts gql.OrganizationAlertsEnabled
}

// organizationMembers returns the organization's ID and slug, all its
// members, and the email of the user running the command. It reads every
// page, so counting admins can't miss any.
func organizationMembers(ctx context.Context, client genq.Client, slug string) (orgID, orgSlug string, members []orgMember, viewer string, err error) {
	_ = `# @genqlient
	query GetOrganizationMembers($slug: String!, $first: Int!, $after: String) {
		organization(slug: $slug) {
			id
			slug
			members(first: $first, after: $after) {
				pageInfo {
					hasNextPage
					endCursor
				}
				edges {
					role
					alertsEnabled
					node {
						id
						email
					}
				}
			}
		}
		viewer {
			email
		}
	}
	`

	var after string
	for {
		resp, err := gql.GetOrganizationMembers(ctx, client, slug, membersPageSize, after)
		if err != nil {
			return "", "", nil, "", err
		}
		orgID, orgSlug, viewer = resp.Organization.Id, resp.Organization.Slug, resp.Viewer.GetEmail()

		page := resp.Organization.Members
		for _, e := range page.Edges {
			members = append(members, orgMember{ID: e.Node.Id, Email: e.Node.Email, Role: e.Role, Alerts: e.AlertsEnabled})
		}

		if !page.PageInfo.HasNextPage || page.PageInfo.EndCursor == "" || page.PageInfo.EndCursor == after {
			return orgID, orgSlug, members, viewer, nil
		}
		after = page.PageInfo.EndCursor
	}
}

// findMember picks the member with email, as `fly orgs remove` does: an exact
// match first, then one that differs only in ASCII case. More than one
// case-insensitive match is an error rather than a guess.
func findMember(members []orgMember, email, orgSlug string) (*orgMember, error) {
	var folded []*orgMember
	for i, m := range members {
		if m.Email == "" {
			continue
		}
		if m.Email == email {
			return &members[i], nil
		}
		if equalFoldASCII(m.Email, email) {
			folded = append(folded, &members[i])
		}
	}

	switch len(folded) {
	case 0:
		return nil, fmt.Errorf("%s isn't a member of %s", email, orgSlug)
	case 1:
		return folded[0], nil
	default:
		return nil, fmt.Errorf("more than one member of %s matches %s when ignoring case; pass the email exactly as listed", orgSlug, email)
	}
}

// memberConfirmPrompt asks the confirmation question; tests replace it.
var memberConfirmPrompt = prompt.Confirm

func confirmMemberUpdate(ctx context.Context, question string) error {
	if flag.GetYes(ctx) {
		return nil
	}

	switch ok, err := memberConfirmPrompt(ctx, question); {
	case prompt.IsNonInteractive(err):
		return prompt.NonInteractiveError("--yes flag must be specified when not running interactively")
	case err != nil:
		return err
	case !ok:
		return errors.New("cancelled; nothing changed")
	}

	return nil
}

func parseRole(s string) (gql.OrganizationMemberRole, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return "", nil
	case "admin":
		return gql.OrganizationMemberRoleAdmin, nil
	case "member":
		return gql.OrganizationMemberRoleMember, nil
	}

	return "", fmt.Errorf("invalid --role %q: use admin or member", s)
}

func parseAlerts(s string) (gql.OrganizationAlertsEnabled, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return "", nil
	case "on", "true", "enabled":
		return gql.OrganizationAlertsEnabledEnabled, nil
	case "off", "false", "disabled":
		return gql.OrganizationAlertsEnabledNotEnabled, nil
	}

	return "", fmt.Errorf("invalid --alerts %q: use on or off", s)
}

func roleName(r gql.OrganizationMemberRole) string {
	return strings.ToLower(string(r))
}

func alertsName(a gql.OrganizationAlertsEnabled) string {
	if a == gql.OrganizationAlertsEnabledEnabled {
		return "on"
	}

	return "off"
}

func withArticle(role string) string {
	if role == "admin" {
		return "an admin"
	}

	return "a " + role
}
