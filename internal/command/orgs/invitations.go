package orgs

import (
	"context"
	"fmt"
	"sort"
	"time"

	genq "github.com/Khan/genqlient/graphql"
	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/gql"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

func newInvitations() *cobra.Command {
	const (
		long = `List and revoke the invitations sent to join an organization. Send a new
one with ` + "`fly orgs invite`" + `. An invitation can't be resent: revoke it and
invite the address again.`
		short = "Manage invitations to an organization"
	)

	cmd := command.New("invitations", short, long, nil)

	cmd.AddCommand(
		newInvitationsList(),
		newInvitationsRevoke(),
	)

	return cmd
}

func newInvitationsList() *cobra.Command {
	const (
		long = `List the invitations to an organization that haven't been accepted yet,
oldest first, with who sent each one and when. Pass ` + "`--all`" + ` to include
accepted invitations too.

Pass the organization slug as an argument, or set ` + "`FLY_ORG`" + `. With neither,
you pick from the organizations you administer in a terminal; without a
terminal, one of them is required.`
		short = "List pending invitations to an organization"
		usage = "list [slug]"
	)

	cmd := command.New(usage, short, long, runInvitationsList,
		command.RequireSession)

	cmd.Aliases = []string{"ls"}
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = `  fly orgs invitations list my-org
  fly orgs invitations list my-org --all --json`

	flag.Add(cmd,
		flag.Bool{
			Name:        "all",
			Description: "Include invitations that were already accepted",
		},
		flag.JSONOutput(),
	)

	return cmd
}

// invitation is one invitation as printed by --json.
type invitation struct {
	ID           string     `json:"id"`
	Email        string     `json:"email"`
	InvitedBy    string     `json:"invited_by"`
	CreatedAt    time.Time  `json:"created_at"`
	Accepted     bool       `json:"accepted"`
	AcceptedAt   *time.Time `json:"accepted_at,omitempty"`
	Organization string     `json:"organization"`
}

func runInvitationsList(ctx context.Context) error {
	selectedOrg, err := OrgFromEnvVarOrFirstArgOrSelect(ctx, AdminOnly)
	if err != nil {
		return err
	}

	_, invs, err := listInvitations(ctx, flyutil.ClientFromContext(ctx).GenqClient(), selectedOrg.Slug)
	if err != nil {
		return err
	}

	if !flag.GetBool(ctx, "all") {
		pending := invs[:0]
		for _, inv := range invs {
			if !inv.Accepted {
				pending = append(pending, inv)
			}
		}
		invs = pending
	}

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, invs)
	}

	if len(invs) == 0 {
		if flag.GetBool(ctx, "all") {
			fmt.Fprintf(io.Out, "No invitations to %s\n", selectedOrg.Slug)
		} else {
			fmt.Fprintf(io.Out, "No pending invitations to %s\n", selectedOrg.Slug)
		}

		return nil
	}

	rows := make([][]string, 0, len(invs))
	for _, inv := range invs {
		accepted := "no"
		if inv.Accepted {
			accepted = "yes"
		}
		rows = append(rows, []string{inv.Email, inv.InvitedBy, inv.CreatedAt.Format(time.RFC3339), accepted})
	}

	return render.Table(io.Out, "", rows, "Email", "Invited By", "Sent", "Accepted")
}

func newInvitationsRevoke() *cobra.Command {
	const (
		long = `Revoke the pending invitations to an organization sent to an email
address, so the links in them stop working. An invitation that was already
accepted can't be revoked; remove the member with ` + "`fly orgs remove`" + `
instead.

Pass the organization slug and the email address as arguments. If ` + "`FLY_ORG`" + `
is set, pass only the email; a slug that names a different organization is
an error. With neither, you pick from the organizations you administer in a
terminal, and with no email you're prompted for one. There's no confirmation
step.`
		short = "Revoke pending invitations to an organization"
		usage = "revoke [slug] [email]"
	)

	cmd := command.New(usage, short, long, runInvitationsRevoke,
		command.RequireSession)

	cmd.Args = cobra.MaximumNArgs(2)
	cmd.Example = `  fly orgs invitations revoke my-org bob@example.com`

	flag.Add(cmd, flag.YesNoop(), flag.JSONOutput())

	return cmd
}

func runInvitationsRevoke(ctx context.Context) error {
	selectedOrg, email, err := orgAndEmailFromArgs(ctx, AdminOnly)
	if err != nil {
		return err
	}

	client := flyutil.ClientFromContext(ctx).GenqClient()

	orgSlug, invs, err := listInvitations(ctx, client, selectedOrg.Slug)
	if err != nil {
		return err
	}

	// Like `fly orgs remove`, prefer the exact email, and fall back to one
	// that differs only in ASCII case.
	matches := func(exact bool) []invitation {
		var found []invitation
		for _, inv := range invs {
			if inv.Email == email || (!exact && equalFoldASCII(inv.Email, email)) {
				found = append(found, inv)
			}
		}

		return found
	}
	candidates := matches(true)
	if len(candidates) == 0 {
		candidates = matches(false)
	}

	var revoked []invitation
	accepted := false
	for _, inv := range candidates {
		if inv.Accepted {
			accepted = true

			continue
		}

		_ = `# @genqlient
		mutation DeleteOrganizationInvitation($invitationId: ID!) {
			deleteOrganizationInvitation(input: {invitationId: $invitationId}) {
				organization {
					id
				}
			}
		}
		`
		if _, err := gql.DeleteOrganizationInvitation(ctx, client, inv.ID); err != nil {
			err = fmt.Errorf("failed revoking the invitation for %s to %s: %w", inv.Email, orgSlug, err)
			if len(revoked) > 0 {
				err = fmt.Errorf("%w (%d other invitation(s) for %s were already revoked)", err, len(revoked), email)
			}

			return err
		}
		revoked = append(revoked, inv)
	}

	if len(revoked) == 0 {
		if accepted {
			return fmt.Errorf("%s already accepted their invitation to %s; remove them with `fly orgs remove %s %s`", email, orgSlug, orgSlug, email)
		}

		return fmt.Errorf("no pending invitation to %s for %s; see them with `fly orgs invitations list %s`", orgSlug, email, orgSlug)
	}

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, revoked)
	}

	noun := "invitation"
	if len(revoked) > 1 {
		noun = fmt.Sprintf("%d invitations", len(revoked))
	}
	fmt.Fprintf(io.Out, "Revoked the %s to %s for %s\n", noun, orgSlug, email)

	return nil
}

// invitationsPageSize is how many invitations each request asks for.
const invitationsPageSize = 100

// listInvitations returns the organization's slug and all its invitations,
// pending and accepted, oldest first.
func listInvitations(ctx context.Context, client genq.Client, slug string) (string, []invitation, error) {
	_ = `# @genqlient
	query GetOrganizationInvitations($slug: String!, $first: Int!, $after: String) {
		organization(slug: $slug) {
			slug
			invitations(first: $first, after: $after) {
				pageInfo {
					hasNextPage
					endCursor
				}
				nodes {
					id
					email
					createdAt
					redeemed
					redeemedAt
					inviter {
						email
					}
				}
			}
		}
	}
	`

	var (
		out     = []invitation{}
		after   string
		orgSlug = slug
	)
	for {
		resp, err := gql.GetOrganizationInvitations(ctx, client, slug, invitationsPageSize, after)
		if err != nil {
			return "", nil, fmt.Errorf("failed listing the invitations to %s: %w", slug, err)
		}
		orgSlug = resp.Organization.Slug

		page := resp.Organization.Invitations
		for _, n := range page.Nodes {
			// The connection's nodes are nullable; skip any the API couldn't
			// resolve rather than print an empty row.
			if n.Id == "" {
				continue
			}
			inv := invitation{
				ID:           n.Id,
				Email:        n.Email,
				InvitedBy:    n.Inviter.Email,
				CreatedAt:    n.CreatedAt,
				Accepted:     n.Redeemed,
				Organization: orgSlug,
			}
			if n.Redeemed && !n.RedeemedAt.IsZero() {
				at := n.RedeemedAt
				inv.AcceptedAt = &at
			}
			out = append(out, inv)
		}

		if !page.PageInfo.HasNextPage || page.PageInfo.EndCursor == "" || page.PageInfo.EndCursor == after {
			break
		}
		after = page.PageInfo.EndCursor
	}

	// The API doesn't promise an order, so sort as the help text says.
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })

	return orgSlug, out, nil
}
