package mpg

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/requestauth/authtest"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

// runPlansJSON runs `fly mpg plans --json` without a terminal for a personal-only
// user whose plan lookup returns plans and plansErr.
func runPlansJSON(t *testing.T, plans []flaps.ManagedPostgresPlan, plansErr error) ([]planOutput, string, error) {
	t.Helper()

	ios, _, stdout, stderr := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), ios)
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: true})
	flags := newPlans().Flags()
	require.NoError(t, flags.Parse(nil))
	ctx = flagctx.NewContext(ctx, flags)

	ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
		ListOrganizationsFunc: func(context.Context, bool) ([]uiex.Organization, error) {
			return []uiex.Organization{{Slug: "personal", RawSlug: "someone", Personal: true, InternalNumericID: 7}}, nil
		},
	})
	checkOrg := authtest.Organization(t, 7)
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		ListManagedPostgresPlansFunc: func(ctx context.Context, slug string) ([]flaps.ManagedPostgresPlan, error) {
			checkOrg(ctx)
			assert.Equal(t, "someone", slug, "the lookup needs the real slug, not personal")

			return plans, plansErr
		},
	})

	err := runPlans(ctx)
	var out []planOutput
	if err == nil {
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &out), stdout.String())
	}

	return out, stderr.String(), err
}

func TestRunPlans(t *testing.T) {
	t.Run("lists the org's plans cheapest first and marks create's default", func(t *testing.T) {
		out, stderr, err := runPlansJSON(t, []flaps.ManagedPostgresPlan{{Plan: "launch"}, {Plan: "basic"}, {Plan: "Performance"}, {Plan: "unknown-new-plan"}}, nil)
		require.NoError(t, err)
		assert.NotContains(t, stderr, "Warning")
		require.Len(t, out, 3)
		assert.Equal(t, planOutput{Plan: "basic", Name: "Basic", CPU: "Shared x 2", Memory: "1 GB", PricePerMonthUSD: 38, Default: true}, out[0])
		assert.Equal(t, "launch", out[1].Plan)
		assert.Equal(t, "performance", out[2].Plan, "plans are listed in lowercase, like the others")
		assert.False(t, out[1].Default)
	})

	t.Run("a plan is found and listed in lowercase in any case the API returns", func(t *testing.T) {
		for _, apiPlan := range []string{"performance", "Performance"} {
			out, _, err := runPlansJSON(t, []flaps.ManagedPostgresPlan{{Plan: apiPlan}}, nil)
			require.NoError(t, err)
			require.Len(t, out, 1, apiPlan)
			want := MPGPlans["Performance"]
			assert.Equal(t, planOutput{Plan: "performance", Name: want.Name, CPU: want.CPU, Memory: want.Memory, PricePerMonthUSD: want.PricePerMo, Default: true}, out[0], apiPlan)
		}
	})

	t.Run("without Basic the cheapest plan is the default", func(t *testing.T) {
		out, _, err := runPlansJSON(t, []flaps.ManagedPostgresPlan{{Plan: "starter"}, {Plan: "dev-256"}}, nil)
		require.NoError(t, err)
		require.Len(t, out, 2)
		assert.Equal(t, "dev-256", out[0].Plan)
		assert.True(t, out[0].Default)
	})

	t.Run("a failed lookup warns and lists every plan", func(t *testing.T) {
		out, stderr, err := runPlansJSON(t, nil, errors.New("boom"))
		require.NoError(t, err)
		assert.Contains(t, stderr, "Warning: boom")
		assert.Len(t, out, len(MPGPlans))
	})

	t.Run("a canceled lookup fails", func(t *testing.T) {
		_, _, err := runPlansJSON(t, nil, context.Canceled)
		assert.ErrorIs(t, err, context.Canceled)
	})
}
