package orgs

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

func flagContext(withOrgFlag bool) context.Context {
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	if withOrgFlag {
		fs.String("org", "", "")
	}

	return flag.NewContext(context.Background(), fs)
}

func TestOrgRequiredError(t *testing.T) {
	orgs := []uiex.Organization{{Slug: "personal"}, {Slug: "acme"}}

	err := orgRequiredError(flagContext(true), orgs, "")
	require.True(t, prompt.IsNonInteractive(err), "still a non-interactive error for callers that check")
	require.Equal(t, "an organization is required when not running interactively: pass its slug with --org or set FLY_ORG (yours: personal, acme)", err.Error())

	err = orgRequiredError(flagContext(false), orgs, "")
	require.Contains(t, err.Error(), "pass its slug as an argument (yours: personal, acme)")
	require.NotContains(t, err.Error(), "--org", "only name --org on commands that have it")

	err = orgRequiredError(flagContext(true), nil, "")
	require.Equal(t, "an organization is required when not running interactively: pass its slug with --org or set FLY_ORG", err.Error())

	var many []uiex.Organization
	for i := range maxOrgsInHint + 3 {
		many = append(many, uiex.Organization{Slug: fmt.Sprintf("org-%d", i)})
	}
	err = orgRequiredError(flagContext(true), many, "")
	require.Contains(t, err.Error(), "org-9, and 3 more; see `fly orgs list`)")
	require.NotContains(t, err.Error(), "org-10")
}

// An orgSlug passed in (callers pass --org or FLY_ORG), or else the first
// argument, is used as is, without listing organizations.
func TestSlugFromArgOrSelectGivenSlug(t *testing.T) {
	for _, tc := range []struct {
		name    string
		orgSlug string
		args    []string
		want    string
	}{
		{name: "org slug", orgSlug: "acme", want: "acme"},
		{name: "org slug wins over argument", orgSlug: "acme", args: []string{"other"}, want: "acme"},
		{name: "first argument", args: []string{"acme", "other"}, want: "acme"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := uiexutil.NewContextWithClient(t.Context(), &mock.UiexClient{
				ListOrganizationsFunc: func(context.Context, bool) ([]uiex.Organization, error) {
					t.Fatal("organizations should not be listed")

					return nil, nil
				},
			})

			fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
			require.NoError(t, fs.Parse(tc.args))

			slug, err := slugFromArgOrSelect(flag.NewContext(ctx, fs), tc.orgSlug)
			require.NoError(t, err)
			require.Equal(t, tc.want, slug)
		})
	}
}

// selectContext is a context with no arguments whose API lists two
// organizations, the personal one last so tests see whether they get sorted.
// It records the adminOnly value of each listing in listed.
func selectContext(t *testing.T, interactive, withOrgFlag bool, listed *[]bool) context.Context {
	return selectContextWithList(t, interactive, withOrgFlag, func(_ context.Context, adminOnly bool) ([]uiex.Organization, error) {
		*listed = append(*listed, adminOnly)

		return []uiex.Organization{
			{Name: "Acme", Slug: "acme"},
			{Name: "Personal", Slug: "personal", Personal: true},
		}, nil
	})
}

func selectContextWithList(t *testing.T, interactive, withOrgFlag bool, list func(context.Context, bool) ([]uiex.Organization, error)) context.Context {
	io, _, _, _ := iostreams.Test()
	io.SetStdinTTY(interactive)
	io.SetStdoutTTY(interactive)

	ctx := iostreams.NewContext(t.Context(), io)
	ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{ListOrganizationsFunc: list})

	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	if withOrgFlag {
		fs.String("org", "", "")
	}

	return flag.NewContext(ctx, fs)
}

func TestSlugFromArgOrSelectPicksOrg(t *testing.T) {
	origSelectOrg := selectOrgPrompt
	t.Cleanup(func() { selectOrgPrompt = origSelectOrg })
	var offered []string
	selectOrgPrompt = func(_ context.Context, orgs []uiex.Organization) (*uiex.Organization, error) {
		offered = nil
		for _, org := range orgs {
			offered = append(offered, org.Slug)
		}
		for i := range orgs {
			if orgs[i].Slug == "acme" {
				return &orgs[i], nil
			}
		}

		return nil, errors.New("acme not offered")
	}

	for _, tc := range []struct {
		name      string
		filters   []Filter
		adminOnly bool
	}{
		{name: "all organizations"},
		{name: "admin only", filters: []Filter{AdminOnly}, adminOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var listed []bool

			slug, err := slugFromArgOrSelect(selectContext(t, true, false, &listed), "", tc.filters...)
			require.NoError(t, err)
			require.Equal(t, "acme", slug)
			require.Equal(t, []bool{tc.adminOnly}, listed)
			require.Equal(t, []string{"personal", "acme"}, offered, "personal organization first")
		})
	}
}

func TestSlugFromArgOrSelectNonInteractive(t *testing.T) {
	for _, tc := range []struct {
		name        string
		withOrgFlag bool
		hint        string
	}{
		{name: "without --org flag", hint: "pass its slug as an argument"},
		{name: "with --org flag", withOrgFlag: true, hint: "pass its slug with --org or set FLY_ORG"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var listed []bool

			slug, err := slugFromArgOrSelect(selectContext(t, false, tc.withOrgFlag, &listed), "")
			require.True(t, prompt.IsNonInteractive(err), "got %v", err)
			require.EqualError(t, err, "an organization is required when not running interactively: "+tc.hint+" (yours: personal, acme)")
			require.Empty(t, slug)
			require.Equal(t, []bool{false}, listed)
		})
	}
}

// Without a terminal, a failed listing still gives the typed error with the
// hint, just without the list of organizations. With one, the error is
// returned as is.
func TestSlugFromArgOrSelectListFails(t *testing.T) {
	listErr := errors.New("boom")
	list := func(context.Context, bool) ([]uiex.Organization, error) { return nil, listErr }

	slug, err := slugFromArgOrSelect(selectContextWithList(t, false, true, list), "")
	require.True(t, prompt.IsNonInteractive(err), "got %v", err)
	require.EqualError(t, err, "an organization is required when not running interactively: pass its slug with --org or set FLY_ORG")
	require.Empty(t, slug)

	slug, err = slugFromArgOrSelect(selectContextWithList(t, true, true, list), "")
	require.ErrorIs(t, err, listErr)
	require.Empty(t, slug)
}
