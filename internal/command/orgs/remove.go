package orgs

import (
	"context"
	"fmt"

	"github.com/pkg/errors"
	"github.com/spf13/cobra"
	fly "github.com/superfly/fly-go"

	"github.com/superfly/flyctl/iostreams"

	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyutil"
)

func newRemove() *cobra.Command {
	const (
		long = `Remove a member from an organization, identified by email. The user must
already be a member; if no member has that email, the command fails. Emails
match without regard to case, but an exact match wins.

Pass the organization slug and the email address as arguments. If ` + "`FLY_ORG`" + `
is set, pass only the email; a slug that names a different organization is
an error. With neither, including when you pass only an email, you pick from
the organizations you administer in a terminal, and with no email you're
prompted for one; without a terminal, both the organization and the email
are required. There's no confirmation step. Afterwards, the command prints a
link to the organization's offboarding checklist.`
		short = "Remove a user from an organization"
		usage = "remove [slug] [email]"
	)

	cmd := command.New(usage, short, long, runRemove,
		command.RequireSession)

	cmd.Args = cobra.MaximumNArgs(2)
	flag.Add(cmd, flag.YesNoop())

	return cmd
}

func runRemove(ctx context.Context) error {
	client := flyutil.ClientFromContext(ctx)
	selectedOrg, email, err := orgAndEmailFromArgs(ctx, AdminOnly)
	if err != nil {
		return err
	}

	org, err := client.GetDetailedOrganizationBySlug(ctx, selectedOrg.Slug)
	if err != nil {
		return err
	}

	id, email, err := memberByEmail(org, email)
	if err != nil {
		return err
	}

	if _, _, err := client.DeleteOrganizationMembership(ctx, org.ID, id); err != nil {
		return fmt.Errorf("failed removing user %s from %s: %w", email, org.Name, err)
	}

	io := iostreams.FromContext(ctx)
	fmt.Fprintf(io.Out, "successfully removed user %s from %s\n", email, org.Name)
	fmt.Fprintf(io.Out, "Offboarding Checklist: https://fly.io/dashboard/%s/offboarding", org.Slug)

	return nil
}

// memberByEmail finds the member with the given email and returns its ID and
// stored email. An exact match wins; otherwise the email is matched without
// regard to case, and more than one such match is an error rather than a guess.
func memberByEmail(org *fly.OrganizationDetails, email string) (id, storedEmail string, err error) {
	var folded []fly.OrganizationMembershipEdge
	for _, m := range org.Members.Edges {
		if m.Node.Email == email {
			return m.Node.ID, m.Node.Email, nil
		}
		if equalFoldASCII(m.Node.Email, email) {
			folded = append(folded, m)
		}
	}

	switch len(folded) {
	case 0:
		return "", "", errors.New("user not found")
	case 1:
		return folded[0].Node.ID, folded[0].Node.Email, nil
	default:
		return "", "", fmt.Errorf("more than one member matches %s when ignoring case; pass the email exactly as `fly orgs show` lists it", email)
	}
}

// equalFoldASCII reports whether a and b are equal ignoring ASCII letter case
// only. strings.EqualFold also folds Unicode, so the Kelvin sign would match
// "k", which is too loose for picking a member to remove without confirmation.
func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}

	return true
}
