package orgs

import (
	"context"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

// With FLY_ORG exported, a different slug argument must not be ignored in
// favour of FLY_ORG, least of all by delete.
func TestSlugArgConflictingWithFlyOrg(t *testing.T) {
	for _, sub := range []struct {
		name string
		cmd  *cobra.Command
		run  func(context.Context) error
		args []string
	}{
		{"delete", newDelete(), runDelete, []string{"staging", "--yes"}},
		{"show", newShow(), runShow, []string{"staging"}},
		{"invite", newInvite(), runInvite, []string{"staging", "bob@example.com"}},
		{"remove", newRemove(), runRemove, []string{"staging", "bob@example.com"}},
	} {
		t.Run(sub.name, func(t *testing.T) {
			t.Setenv("FLY_ORG", "prod")

			ios, _, _, _ := iostreams.Test()
			ctx := iostreams.NewContext(t.Context(), ios)
			var looked []string
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
				GetOrganizationFunc: func(_ context.Context, slug string) (*uiex.Organization, error) {
					looked = append(looked, slug)

					return &uiex.Organization{Slug: slug}, nil
				},
			})

			require.NoError(t, sub.cmd.Flags().Parse(sub.args))
			err := sub.run(flag.NewContext(ctx, sub.cmd.Flags()))
			require.ErrorContains(t, err, `"staging" doesn't match "prod"`)
			require.Empty(t, looked, "no organization should be looked up")
		})
	}
}

func TestSlugArgMatchingFlyOrg(t *testing.T) {
	t.Setenv("FLY_ORG", "prod")

	cmd := newShow()
	require.NoError(t, cmd.Flags().Parse([]string{"prod"}))
	ios, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), ios)
	ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
		GetOrganizationFunc: func(_ context.Context, slug string) (*uiex.Organization, error) {
			return &uiex.Organization{Slug: slug}, nil
		},
	})

	org, err := orgFromSlugArg(flag.NewContext(ctx, cmd.Flags()))
	require.NoError(t, err)
	require.Equal(t, "prod", org.Slug)
}
