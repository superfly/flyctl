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
			{"lone email with no admin orgs listed", []string{"bob@example.com"}, func(t *testing.T, err error) { require.True(t, prompt.IsNonInteractive(err), "got %v", err) }},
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
			{name: "lone email without env org", args: []string{email}, wantErr: "an organization is required when not running interactively: pass its slug before the email, or set FLY_ORG (yours: alex-personal, acme)"},
			{name: "email before slug without env org", args: []string{email, "acme"}, wantErr: `"bob@example.com" looks like an email; pass the organization slug before the email`},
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
					ListOrganizationsFunc: func(_ context.Context, adminOnly bool) ([]uiex.Organization, error) {
						require.True(t, adminOnly, "invite/remove org selection should filter to AdminOnly")

						return []uiex.Organization{
							{ID: "acme-id", Name: "Acme", Slug: "acme"},
							{ID: "alex-personal-id", Name: "Personal", Slug: "alex-personal", Personal: true},
						}, nil
					},
					GetOrganizationFunc: func(_ context.Context, slug string) (*uiex.Organization, error) {
						lookups++
						require.NotContains(t, slug, "@", "email must not be looked up as an organization slug")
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

func TestRemoveMatchesEmailCaseInsensitively(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  string
		args []string
	}{
		{name: "positional slug", args: []string{"acme", "Bob@Example.com"}},
		{name: "env org", env: "acme", args: []string{"Bob@Example.com"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("FLY_ORG", tc.env)

			var removedOrg, removedUser string

			io, _, _, _ := iostreams.Test()
			ctx := config.NewContext(iostreams.NewContext(t.Context(), io), &config.Config{})
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
				GetOrganizationFunc: func(_ context.Context, slug string) (*uiex.Organization, error) {
					return &uiex.Organization{ID: slug + "-id", Slug: slug}, nil
				},
			})
			ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
				GetDetailedOrganizationBySlugFunc: func(_ context.Context, slug string) (*fly.OrganizationDetails, error) {
					d := &fly.OrganizationDetails{ID: slug + "-id", Name: "Acme", Slug: slug}
					d.Members.Edges = []fly.OrganizationMembershipEdge{
						{Node: fly.User{ID: "u1", Email: "bob@example.com"}},
					}

					return d, nil
				},
				DeleteOrganizationMembershipFunc: func(_ context.Context, orgID, userID string) (string, string, error) {
					removedOrg, removedUser = orgID, userID

					return "", "", nil
				},
			})

			cmd := newRemove()
			require.NoError(t, cmd.Flags().Parse(tc.args))
			require.NoError(t, runRemove(flag.NewContext(ctx, cmd.Flags())))
			require.Equal(t, "acme-id", removedOrg)
			require.Equal(t, "u1", removedUser)
		})
	}
}

// Without FLY_ORG, a lone email argument prompts to pick an organization and
// uses that argument as the email instead of looking it up as a slug.
func TestInviteAndRemoveLoneEmailSelectsOrg(t *testing.T) {
	origSelectOrg := selectOrgPrompt
	t.Cleanup(func() { selectOrgPrompt = origSelectOrg })

	selectOrgPrompt = func(_ context.Context, orgs []uiex.Organization) (*uiex.Organization, error) {
		for i := range orgs {
			if orgs[i].Slug == "acme" {
				return &orgs[i], nil
			}
		}

		return nil, errors.New("acme not offered")
	}

	for _, sub := range []string{"invite", "remove"} {
		t.Run(sub, func(t *testing.T) {
			t.Setenv("FLY_ORG", "")

			var gotOrg, gotEmail string
			var listedAdminOnly bool

			io, _, _, _ := iostreams.Test()
			ctx := config.NewContext(iostreams.NewContext(t.Context(), io), &config.Config{})
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
				ListOrganizationsFunc: func(_ context.Context, adminOnly bool) ([]uiex.Organization, error) {
					listedAdminOnly = adminOnly

					return []uiex.Organization{
						{ID: "acme-id", Name: "Acme", Slug: "acme"},
						{ID: "personal-id", Name: "Personal", Slug: "personal", Personal: true},
					}, nil
				},
				GetOrganizationFunc: func(_ context.Context, slug string) (*uiex.Organization, error) {
					require.Equal(t, "acme", slug, "only the selected organization slug should be looked up")

					return &uiex.Organization{ID: slug + "-id", Name: "Acme", Slug: slug}, nil
				},
			})
			ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
				GetDetailedOrganizationBySlugFunc: func(_ context.Context, slug string) (*fly.OrganizationDetails, error) {
					d := &fly.OrganizationDetails{ID: slug + "-id", Name: "Acme", Slug: slug}
					d.Members.Edges = []fly.OrganizationMembershipEdge{
						{Node: fly.User{ID: "u1", Email: "bob@example.com"}},
					}

					return d, nil
				},
				DeleteOrganizationMembershipFunc: func(_ context.Context, orgID, userID string) (string, string, error) {
					gotOrg, gotEmail = orgID, map[string]string{"u1": "bob@example.com"}[userID]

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

			require.NoError(t, cmd.Flags().Parse([]string{"bob@example.com"}))
			require.NoError(t, run(flag.NewContext(ctx, cmd.Flags())))
			require.True(t, listedAdminOnly)
			require.Equal(t, "acme-id", gotOrg)
			require.Equal(t, "bob@example.com", gotEmail)
		})
	}
}

func TestMemberByEmail(t *testing.T) {
	org := func(emails ...string) *fly.OrganizationDetails {
		var o fly.OrganizationDetails
		for i, e := range emails {
			var edge fly.OrganizationMembershipEdge
			edge.Node.ID = fmt.Sprintf("u%d", i+1)
			edge.Node.Email = e
			o.Members.Edges = append(o.Members.Edges, edge)
		}

		return &o
	}

	id, stored, err := memberByEmail(org("alice@example.com", "bob@example.com"), "Bob@Example.com")
	require.NoError(t, err)
	require.Equal(t, "u2", id)
	require.Equal(t, "bob@example.com", stored)

	// An exact match wins over an earlier match that differs only in case.
	id, _, err = memberByEmail(org("Bob@example.com", "bob@example.com"), "bob@example.com")
	require.NoError(t, err)
	require.Equal(t, "u2", id)

	_, _, err = memberByEmail(org("Bob@example.com", "bob@Example.com"), "BOB@EXAMPLE.COM")
	require.ErrorContains(t, err, "more than one member matches")

	// Only ASCII letters fold: the Kelvin sign doesn't match "k".
	_, _, err = memberByEmail(org("kim@example.com"), "\u212aim@example.com")
	require.EqualError(t, err, "user not found")

	_, _, err = memberByEmail(org("alice@example.com"), "bob@example.com")
	require.EqualError(t, err, "user not found")
}

// In a terminal, an admin-only picker with nothing to offer says why instead of
// opening an empty prompt.
func TestSelectOrgSlugNoAdminOrgs(t *testing.T) {
	origSelectOrg := selectOrgPrompt
	t.Cleanup(func() { selectOrgPrompt = origSelectOrg })
	selectOrgPrompt = func(context.Context, []uiex.Organization) (*uiex.Organization, error) {
		t.Fatal("the picker should not open with no organizations")

		return nil, nil
	}

	io, _, _, _ := iostreams.Test()
	io.SetStdinTTY(true)
	io.SetStdoutTTY(true)
	ctx := iostreams.NewContext(t.Context(), io)
	ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
		ListOrganizationsFunc: func(context.Context, bool) ([]uiex.Organization, error) {
			return nil, nil
		},
	})

	_, err := selectOrgSlug(ctx, slugBeforeEmailHint, AdminOnly)
	require.EqualError(t, err, "found no organizations you administer to pick from: pass its slug before the email, or set FLY_ORG")
}

// Without a terminal, the error stays typed as non-interactive and keeps the
// hint, since an empty list doesn't prove a slug wouldn't work.
func TestSelectOrgSlugNoAdminOrgsNonInteractive(t *testing.T) {
	io, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), io)
	ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
		ListOrganizationsFunc: func(context.Context, bool) ([]uiex.Organization, error) {
			return nil, nil
		},
	})

	_, err := selectOrgSlug(ctx, slugBeforeEmailHint, AdminOnly)
	require.True(t, prompt.IsNonInteractive(err))
	require.EqualError(t, err, "an organization is required when not running interactively: pass its slug before the email, or set FLY_ORG")
}
