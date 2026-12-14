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
		out, stderr, err := runPlansJSON(t, []flaps.ManagedPostgresPlan{{Plan: "launch"}, {Plan: "basic"}, {Plan: "performance"}, {Plan: "unknown-new-plan"}}, nil)
		require.NoError(t, err)
		assert.NotContains(t, stderr, "Warning")
		require.Len(t, out, 3)
		assert.Equal(t, planOutput{Plan: "basic", Name: "Basic", CPU: "Shared x 2", Memory: "1 GB", PricePerMonthUSD: 38, Default: true}, out[0])
		assert.Equal(t, "launch", out[1].Plan)
		assert.Equal(t, "Performance", out[2].Plan, "plan is the key --plan and the API take")
		assert.False(t, out[1].Default)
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

// fly launch asks this before it picks a plan nobody confirmed. The lookup
// goes out for the real slug with the organization's own token, and a failed
// one is not a yes.
func TestPlanAvailable(t *testing.T) {
	for _, tc := range []struct {
		name     string
		plans    []flaps.ManagedPostgresPlan
		plansErr error
		orgErr   error
		want     bool
		wantErr  bool
	}{
		{name: "offered", plans: []flaps.ManagedPostgresPlan{{Plan: "basic"}, {Plan: "dev-256"}}, want: true},
		{name: "offered under another case", plans: []flaps.ManagedPostgresPlan{{Plan: "DEV-256"}}, want: true},
		{name: "not offered", plans: []flaps.ManagedPostgresPlan{{Plan: "basic"}}},
		{name: "failed plan lookup", plansErr: errors.New("lookup failed"), wantErr: true},
		{name: "failed organization lookup", orgErr: errors.New("no such organization"), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := uiexutil.NewContextWithClient(context.Background(), &mock.UiexClient{
				GetOrganizationFunc: func(_ context.Context, slug string) (*uiex.Organization, error) {
					assert.Equal(t, "personal", slug)
					if tc.orgErr != nil {
						return nil, tc.orgErr
					}

					return &uiex.Organization{Slug: "personal", RawSlug: "someone", Personal: true, InternalNumericID: 7}, nil
				},
			})
			checkOrg := authtest.Organization(t, 7)
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				ListManagedPostgresPlansFunc: func(ctx context.Context, slug string) ([]flaps.ManagedPostgresPlan, error) {
					checkOrg(ctx)
					assert.Equal(t, "someone", slug, "the lookup needs the real slug, not personal")

					return tc.plans, tc.plansErr
				},
			})

			got, err := PlanAvailable(ctx, "personal", "dev-256")
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.wantErr, err != nil, "%v", err)
		})
	}
}
