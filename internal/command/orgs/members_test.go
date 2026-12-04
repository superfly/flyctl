package orgs

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"

	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

var errOrgLookup = errors.New("org lookup failed")

// A failure before the membership changes must not look like success.
func TestInviteAndRemoveReturnErrors(t *testing.T) {
	t.Setenv("FLY_ORG", "")

	for _, sub := range []struct {
		name string
		cmd  *cobra.Command
		run  func(context.Context) error
	}{
		{"invite", newInvite(), runInvite},
		{"remove", newRemove(), runRemove},
	} {
		for _, tc := range []struct {
			name  string
			args  []string
			check func(*testing.T, error)
		}{
			{"unknown org", []string{"typo", "bob@example.com"}, func(t *testing.T, err error) { require.ErrorIs(t, err, errOrgLookup) }},
			{"no org", nil, func(t *testing.T, err error) { require.True(t, prompt.IsNonInteractive(err), "got %v", err) }},
			{"no email", []string{"acme"}, func(t *testing.T, err error) { require.True(t, prompt.IsNonInteractive(err), "got %v", err) }},
		} {
			t.Run(sub.name+" "+tc.name, func(t *testing.T) {
				io, _, _, _ := iostreams.Test()
				ctx := iostreams.NewContext(t.Context(), io)
				ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
					GetOrganizationFunc: func(_ context.Context, slug string) (*uiex.Organization, error) {
						if slug != "acme" {
							return nil, errOrgLookup
						}

						return &uiex.Organization{Slug: slug}, nil
					},
				})
				ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
					GetDetailedOrganizationBySlugFunc: func(context.Context, string) (*fly.OrganizationDetails, error) {
						return &fly.OrganizationDetails{}, nil
					},
				})

				require.NoError(t, sub.cmd.Flags().Parse(tc.args))
				tc.check(t, sub.run(flag.NewContext(ctx, sub.cmd.Flags())))
			})
		}
	}
}

func TestRemoveReturnsOrganizationDetailsError(t *testing.T) {
	t.Setenv("FLY_ORG", "")

	io, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), io)
	ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
		GetOrganizationFunc: func(_ context.Context, slug string) (*uiex.Organization, error) {
			return &uiex.Organization{Slug: slug}, nil
		},
	})
	ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
		GetDetailedOrganizationBySlugFunc: func(context.Context, string) (*fly.OrganizationDetails, error) {
			return nil, errOrgLookup
		},
	})

	cmd := newRemove()
	require.NoError(t, cmd.Flags().Parse([]string{"acme", "bob@example.com"}))
	require.ErrorIs(t, runRemove(flag.NewContext(ctx, cmd.Flags())), errOrgLookup)
}

// The email is the second argument when the slug is positional and the first
// when the organization comes from FLY_ORG. A slug that names a different
// organization than FLY_ORG is an error, never the email, and must not touch
// any organization. invite and remove have no --org flag, so only FLY_ORG is
// tested.
func TestInviteAndRemoveOrgAndEmailSources(t *testing.T) {
	const email = "bob@example.com"

	for _, sub := range []string{"invite", "remove"} {
		for _, tc := range []struct {
			name      string
			env       string
			args      []string
			wantOrg   string
			wantErr   string
			wantEmail string
		}{
			{name: "positional slug", args: []string{"acme", email}, wantOrg: "acme", wantEmail: email},
			{name: "positional slug other member", args: []string{"acme", "carol@example.com"}, wantOrg: "acme", wantEmail: "carol@example.com"},
			{name: "env org and email", env: "acme", args: []string{email}, wantOrg: "acme", wantEmail: email},
			{name: "env org with matching slug", env: "acme", args: []string{"acme", email}, wantOrg: "acme", wantEmail: email},
			{name: "env org with slug in other case", env: "Acme", args: []string{"acme", email}, wantOrg: "acme", wantEmail: email},
			{name: "personal alias with real slug", env: "personal", args: []string{"alex-personal", email}, wantOrg: "alex-personal", wantEmail: email},
			{name: "env org with only matching slug", env: "acme", args: []string{"acme"}, wantErr: "email argument must be specified"},
			{name: "env org with other slug", env: "personal", args: []string{"acme", email}, wantErr: "conflicts with FLY_ORG"},
			{name: "env org with only other slug", env: "personal", args: []string{"acme"}, wantErr: "neither an email nor the FLY_ORG organization"},
			{name: "real personal slug with personal alias", env: "alex-personal", args: []string{"personal", email}, wantOrg: "alex-personal", wantEmail: email},
			{name: "env org with email first", env: "acme", args: []string{email, "acme"}, wantErr: "FLY_ORG is set to"},
			{name: "unknown env org with other slug", env: "typo-org", args: []string{"acme", email}, wantErr: "conflicts with FLY_ORG"},
			{name: "env org with unknown slug", env: "acme", args: []string{"nope", email}, wantErr: "conflicts with FLY_ORG"},
			{name: "env org lookup fails", env: "down-org", args: []string{"acme", email}, wantErr: errOrgLookup.Error()},
		} {
			t.Run(sub+" "+tc.name, func(t *testing.T) {
				t.Setenv("FLY_ORG", tc.env)

				var gotOrg, gotEmail string
				var lookups int

				io, _, _, _ := iostreams.Test()
				ctx := config.NewContext(iostreams.NewContext(t.Context(), io), &config.Config{})
				ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
					GetOrganizationFunc: func(_ context.Context, slug string) (*uiex.Organization, error) {
						lookups++
						// The API resolves the personal alias and ignores case.
						switch slug {
						case "personal":
							slug = "alex-personal"
						case "Acme":
							slug = "acme"
						case "typo-org", "nope":
							return nil, fmt.Errorf("lookup %s: %w", slug, uiex.ErrOrganizationNotFound)
						case "down-org":
							return nil, errOrgLookup
						}

						return &uiex.Organization{ID: slug + "-id", Slug: slug}, nil
					},
				})
				ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
					GetDetailedOrganizationBySlugFunc: func(_ context.Context, slug string) (*fly.OrganizationDetails, error) {
						d := &fly.OrganizationDetails{ID: slug + "-id", Slug: slug}
						d.Members.Edges = []fly.OrganizationMembershipEdge{
							{Node: fly.User{ID: "u1", Email: email}},
							{Node: fly.User{ID: "u2", Email: "carol@example.com"}},
						}

						return d, nil
					},
					DeleteOrganizationMembershipFunc: func(_ context.Context, orgID, userID string) (string, string, error) {
						// Map the removed member back to its email, so the
						// assertion checks which member the command picked.
						gotOrg, gotEmail = orgID, map[string]string{"u1": email, "u2": "carol@example.com"}[userID]

						return "", "", nil
					},
					CreateOrganizationInviteFunc: func(_ context.Context, orgID, e string) (*fly.Invitation, error) {
						gotOrg, gotEmail = orgID, e

						return &fly.Invitation{Email: e, Organization: &fly.Organization{Slug: orgID}}, nil
					},
				})

				var cmd *cobra.Command
				var run func(context.Context) error
				if sub == "invite" {
					cmd, run = newInvite(), runInvite
				} else {
					cmd, run = newRemove(), runRemove
				}
				require.NoError(t, cmd.Flags().Parse(tc.args))

				err := run(flag.NewContext(ctx, cmd.Flags()))
				if tc.wantErr != "" {
					require.ErrorContains(t, err, tc.wantErr)
					require.Empty(t, gotOrg, "no membership should be changed")

					return
				}

				require.NoError(t, err)
				require.LessOrEqual(t, lookups, 2, "each organization is looked up at most once")
				require.Equal(t, tc.wantOrg+"-id", gotOrg)
				require.Equal(t, tc.wantEmail, gotEmail)
			})
		}
	}
}
