package prompt_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

func TestExplicitOrgSlug(t *testing.T) {
	personal := uiex.Organization{Slug: "personal", RawSlug: "someone-123", Personal: true}
	team := uiex.Organization{Slug: "team", RawSlug: "team"}
	ios, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), ios)
	ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
		ListOrganizationsFunc: func(context.Context, bool) ([]uiex.Organization, error) {
			return []uiex.Organization{personal, team}, nil
		},
	})

	for slug, want := range map[string]uiex.Organization{"personal": personal, "someone-123": personal, "team": team} {
		t.Run(slug, func(t *testing.T) {
			org, err := prompt.Org(config.NewContext(ctx, &config.Config{Organization: slug}))
			require.NoError(t, err)
			require.Equal(t, want, *org)
		})
	}

	t.Run("listed slug takes precedence over raw slug", func(t *testing.T) {
		personal.RawSlug = team.Slug
		org, err := prompt.Org(config.NewContext(ctx, &config.Config{Organization: team.Slug}))
		require.NoError(t, err)
		require.Equal(t, team, *org)
	})

	_, err := prompt.Org(config.NewContext(ctx, &config.Config{Organization: "unknown"}))
	require.EqualError(t, err, "organization unknown not found")
}
