package billing

import (
	"context"

	"github.com/superfly/flyctl/gql"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/prompt"
)

type organization = gql.GetBillingOrganizationOrganization

func selectOrg(ctx context.Context) (*organization, error) {
	slug := flag.GetOrg(ctx)
	if slug == "" {
		org, err := prompt.Org(ctx)
		if err != nil {
			return nil, err
		}
		slug = org.Slug
	}

	return getOrg(ctx, slug)
}

func getOrg(ctx context.Context, slug string) (*organization, error) {
	_ = `# @genqlient
	query GetBillingOrganization($slug: String!) {
		organization(slug: $slug) {
			name
			rawSlug
			billingStatus
			billedByParent
			isCreditCardSaved
			creditBalance
			viewerRole
		}
	}
	`

	resp, err := gql.GetBillingOrganization(ctx, flyutil.ClientFromContext(ctx).GenqClient(), slug)
	if err != nil {
		return nil, err
	}

	return &resp.Organization, nil
}
