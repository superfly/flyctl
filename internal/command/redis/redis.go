package redis

import (
	"context"
	"fmt"

	genq "github.com/Khan/genqlient/graphql"
	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/gql"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flyutil"
)

// redisProvider names Upstash Redis to the add-on mutations and queries that
// look an add-on up by name, so they can't land on another provider's add-on
// with the same name.
const redisProvider = string(gql.AddOnTypeUpstashRedis)

// getRedis looks up the Upstash Redis database called name. The API can still
// answer with another provider's add-on of that name, such as a Tigris
// bucket, so a provider that comes back is checked too. One that doesn't come
// back is let through: the schema allows a null provider, and rejecting it
// could lock users out of real Redis databases.
func getRedis(ctx context.Context, client genq.Client, name string) (*gql.GetAddOnAddOn, error) {
	response, err := gql.GetAddOn(ctx, client, name, redisProvider)
	if err != nil {
		return nil, err
	}

	addOn := &response.AddOn
	if addOn.Id == "" && addOn.Name == "" {
		return nil, fmt.Errorf("no Upstash Redis database named %q; `fly redis list` shows them", name)
	}
	if provider := addOn.AddOnProvider.Name; provider != "" && provider != redisProvider {
		return nil, fmt.Errorf("%q is a %s add-on, not an Upstash Redis database; `fly redis list` shows your Redis databases", name, provider)
	}

	return addOn, nil
}

// TODO: make internal once the open command has been deprecated
func New() (cmd *cobra.Command) {
	const (
		short = "Manage Upstash Redis databases"
		long  = `Create and manage Redis databases run by Upstash. A database belongs to
an organization rather than an app, and apps in that organization
connect to it with the URL shown by ` + "`fly redis status`" + `.

Start with ` + "`fly redis create`" + `. Use ` + "`fly redis connect`" + ` for a redis-cli
session and ` + "`fly redis plans`" + ` to compare plans.`
	)

	cmd = command.New("redis", short, long, nil)

	cmd.AddCommand(
		newCreate(),
		newList(),
		newDestroy(),
		newStatus(),
		newPlans(),
		newUpdate(),
		newConnect(),
		newDashboard(),
		newReset(),
		newProxy(),
		newAttach(),
	)

	return cmd
}

func GetExcludedRegions(ctx context.Context) (excludedRegions []string, err error) {
	client := flyutil.ClientFromContext(ctx).GenqClient()

	response, err := gql.GetAddOnProvider(ctx, client, "upstash_redis")
	if err != nil {
		return nil, err
	}

	for _, region := range response.AddOnProvider.ExcludedRegions {
		excludedRegions = append(excludedRegions, region.Code)
	}

	return
}
