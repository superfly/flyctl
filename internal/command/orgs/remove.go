package orgs

import (
	"context"
	"fmt"
	"strings"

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
already be a member; if no member has that email, the command fails.

Pass the organization slug and the email address as arguments. If ` + "`FLY_ORG`" + `
is set, pass only the email; a slug that names a different organization is
an error. With neither, you pick from the organizations you
administer in a terminal, and with no email you're prompted for one; without
a terminal, both the organization and the email are required. There's no
confirmation step. Afterwards, the command prints a link to the
organization's offboarding checklist.`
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

	id, err := memberIDByEmail(org, email)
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

// memberIDByEmail finds the member with the given email. An exact match wins;
// otherwise the email is matched without regard to case, and more than one
// such match is an error rather than a guess.
func memberIDByEmail(org *fly.OrganizationDetails, email string) (string, error) {
	var folded []string
	for _, m := range org.Members.Edges {
		if m.Node.Email == email {
			return m.Node.ID, nil
		}
		if strings.EqualFold(m.Node.Email, email) {
			folded = append(folded, m.Node.ID)
		}
	}

	switch len(folded) {
	case 0:
		return "", errors.New("user not found")
	case 1:
		return folded[0], nil
	default:
		return "", fmt.Errorf("more than one member matches %s when ignoring case; pass the email exactly as `fly orgs show` lists it", email)
	}
}
