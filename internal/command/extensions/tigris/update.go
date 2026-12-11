package tigris

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/gql"
	"github.com/superfly/flyctl/internal/command"
	extensions_core "github.com/superfly/flyctl/internal/command/extensions/core"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/iostreams"
)

func update() (cmd *cobra.Command) {
	const (
		short = "Update an existing Tigris object storage bucket"
		long  = `Change the settings of an existing Tigris bucket, given by name as the
argument. You can make it public or private, set or clear a shadow
bucket, and set or clear a custom domain. Settings you don't pass stay
as they are, except within a shadow bucket. When the update succeeds,
the bucket's status is printed.

Setting a shadow bucket replaces its whole configuration, so pass all
five of ` + "`--shadow-access-key`" + `, ` + "`--shadow-secret-key`" + `, ` + "`--shadow-region`" + `,
` + "`--shadow-name`" + ` and ` + "`--shadow-endpoint`" + `. Write-through is turned off
unless you also pass ` + "`--shadow-write-through`" + `, which does nothing on its
own.

Before a custom domain is set, you're asked to confirm that you've
created a DNS CNAME record pointing the domain at the bucket's name
followed by ` + "`.t3.tigrisbucket.io`" + `. ` + "`--yes`" + ` skips the confirmation, and
is required without a terminal.`
	)

	cmd = command.New("update <bucket_name>", short, long, runUpdate, command.RequireSession, command.LoadAppNameIfPresent)
	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.Org(),
		extensions_core.SharedFlags,

		flag.String{
			Name:        "custom-domain",
			Description: "A custom domain name pointing at your bucket",
		},

		flag.Bool{
			Name:        "clear-shadow",
			Description: "Remove an existing shadow bucket",
		},

		flag.Bool{
			Name:        "clear-custom-domain",
			Description: "Remove a custom domain from a bucket",
		},

		flag.Bool{
			Name:        "private",
			Description: "Set a public bucket to be private",
		},
		SharedFlags,
	)

	// The bucket is found by its name, so these don't select anything.
	for _, name := range []string{"app", "config", "org"} {
		_ = cmd.Flags().MarkDeprecated(name, "it is ignored; the bucket is found by its name")
	}

	return cmd
}

func runUpdate(ctx context.Context) (err error) {
	io := iostreams.FromContext(ctx)

	client := flyutil.ClientFromContext(ctx).GenqClient()

	id := flag.FirstArg(ctx)
	response, err := gql.GetAddOn(ctx, client, id, string(gql.AddOnTypeTigris))
	if err != nil {
		return
	}
	addOn := response.AddOn

	options, _ := addOn.Options.(map[string]any)

	if options == nil {
		options = make(map[string]any)
	}

	metadata := addOn.Metadata
	if metadata == nil {
		metadata = make(map[string]any)
	}

	accessKey := flag.GetString(ctx, "shadow-access-key")
	secretKey := flag.GetString(ctx, "shadow-secret-key")
	region := flag.GetString(ctx, "shadow-region")
	shadowName := flag.GetString(ctx, "shadow-name")
	endpoint := flag.GetString(ctx, "shadow-endpoint")
	clearShadow := flag.GetBool(ctx, "clear-shadow")

	// Check for shadow bucket values
	shadowBucketSpecified, err := isShadowBucketSpecified(accessKey, secretKey, region, shadowName, endpoint)
	if err != nil {
		return err
	}

	if clearShadow && shadowBucketSpecified {
		return fmt.Errorf("You cannot specify both --clear-shadow-bucket and shadow bucket fields")
	}

	if clearShadow {
		options["shadow_bucket"] = map[string]any{}
	} else if shadowBucketSpecified {
		writeThrough := flag.GetBool(ctx, "shadow-write-through")
		if !flag.IsSpecified(ctx, "shadow-write-through") {
			if existing, ok := options["shadow_bucket"].(map[string]any); ok {
				if existingWriteThrough, ok := existing["write_through"].(bool); ok {
					writeThrough = existingWriteThrough
				}
			}
		}

		options["shadow_bucket"] = map[string]any{
			"access_key":    accessKey,
			"secret_key":    secretKey,
			"region":        region,
			"name":          shadowName,
			"endpoint":      endpoint,
			"write_through": writeThrough,
		}
	}

	if flag.IsSpecified(ctx, "private") {
		options["public"] = false
	} else if flag.IsSpecified(ctx, "public") {
		options["public"] = flag.GetBool(ctx, "public")
	}

	if flag.IsSpecified(ctx, "no-accelerate") {
		options["accelerate"] = false
	} else if flag.IsSpecified(ctx, "accelerate") {
		options["accelerate"] = flag.GetBool(ctx, "accelerate")
	}

	if flag.IsSpecified(ctx, "custom-domain") {
		domain := flag.GetString(ctx, "custom-domain")
		if len(domain) > 0 && flag.GetBool(ctx, "clear-custom-domain") {
			return fmt.Errorf("You cannot specify both --custom-domain and --clear-custom-domain")
		}

		confirm := false
		if !flag.GetYes(ctx) {
			fmt.Fprintf(io.Out, "Before continuing, set a DNS CNAME record to enable your custom domain: %s -> %s\n\n", domain, addOn.Name+".t3.tigrisbucket.io")
			confirm, err = prompt.Confirm(ctx, "Continue with the update?")
		} else {
			fmt.Fprintf(io.Out, "By specifying the --yes flag you have agreed to set a DNS CNAME record to enable your custom domain: %s -> %s\n\n", domain, addOn.Name+".t3.tigrisbucket.io")
			confirm = true
		}

		if err != nil || !confirm {
			return err
		}

		options["website"] = map[string]any{
			"domain_name": domain,
		}
	}

	if flag.GetBool(ctx, "clear-custom-domain") {
		options["website"] = map[string]any{
			"domain_name": "",
		}
	}

	_, err = gql.UpdateAddOn(ctx, client, addOn.Id, addOn.AddOnPlan.Id, []string{}, options, metadata)
	if err != nil {
		return
	}

	err = runStatus(ctx)

	return err
}
