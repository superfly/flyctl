package sprites

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyerr"
)

func newConnectors() *cobra.Command {
	const (
		short = "Find third-party API connectors a sprite can use"

		long = `Find the third-party API connectors a sprite can use without an API key.

Connectors call third-party APIs with credentials the organization holds, so
the sprite never sees them. The connector gateway answers for the sprite
that calls it, so these commands run sprite-env in the target sprite and print
what it prints. The list has three buckets:

  connections   connectors the sprite may call at their gateway_base_url
  restricted    connectors the sprite's access policy denies (manage_url,
                access_reason)
  available     providers that can be set up from the dashboard, including
                ones already connected (setup_url for a person)

Run 'find' before asking anyone for an API key or token.
`
	)

	cmd := command.New("connectors", short, long, nil)
	cmd.Aliases = []string{"connector"}

	cmd.AddCommand(
		newConnectorsList(),
		newConnectorsFind(),
	)

	return cmd
}

func newConnectorsList() *cobra.Command {
	const (
		short = "List the connectors a sprite can see"

		long = `Print the connector gateway's list for the sprite, GET <gateway>/v1/gateway/list,
as returned. The output is JSON, with or without --json.

If the gateway fails, its response body is printed on stderr and the
command exits 1.
`
	)

	cmd := newCommand("list [flags]", short, long, runConnectors("list"))
	cmd.Args = cobra.NoArgs
	cmd.Aliases = []string{"ls"}
	cmd.Example = `  fly sprites connectors list
  fly sprites connectors list -s my-sprite | jq '.connections[].provider'`

	flag.Add(cmd, flag.JSONOutput())

	return cmd
}

func newConnectorsFind() *cobra.Command {
	const (
		short = "Find the connector for a service, host or URL"

		long = `Match a service name, keyword, host or URL against the connectors the sprite
can see, and print the best match as JSON, with or without --json.

The result has a "match" of connected, restricted, available, unsupported or
none, the matching "connector", up to 5 runner-up "candidates", and a
"next_step" to act on or relay. A connected connector is called at its
gateway_base_url without an Authorization header: the gateway attaches the
credential. For its request paths, see its usage_snippet or the provider's
examples at GET <gateway>/v1/gateway/list?provider=<provider>.

Quote a query that has more than one word. Exits 1 on errors, including a
gateway response that is not a connector list.
`
	)

	cmd := newCommand("find [flags] <service or host>", short, long, runConnectors("find"))
	cmd.Aliases = []string{"search"}
	cmd.Example = `  fly sprites connectors find grafana
  fly sprites connectors find "hugging face"
  fly sprites connectors find https://api.github.com/repos/acme/web/issues
  fly sprites connectors find slack -s my-sprite | jq -r .next_step`
	cmd.Args = func(_ *cobra.Command, args []string) error {
		switch {
		case len(args) == 0 || args[0] == "":
			return errors.New("service or host required")
		case len(args) > 1:
			return flyerr.WithSuggestion(
				fmt.Errorf("find takes one query, got %d arguments", len(args)),
				"Quote a multi-word query, such as fly sprites connectors find \"hugging face\".",
			)
		}

		return nil
	}

	flag.Add(cmd, flag.JSONOutput())

	return cmd
}

// connectorsScript runs the sprite's own `sprite-env connectors`, taking the
// subcommand and its arguments as "$@". sprite-env is found on the sprite's
// PATH, or in /.sprite/bin where sprites keep it.
const connectorsScript = `PATH="$PATH:/.sprite/bin" exec sprite-env connectors "$@"`

// runConnectors runs `sprite-env connectors <subcommand>` in the target
// sprite. The gateway identifies the sprite by where the request comes from,
// so only the sprite can ask for its connectors. Its output and exit status,
// such as 1 when the gateway fails, are passed through.
func runConnectors(subcommand string) runner {
	return func(ctx context.Context, s *session) error {
		sprite, err := s.sprite(ctx, "")
		if err != nil {
			return err
		}

		args := append([]string{"sh", "-c", connectorsScript, "sprite-env", subcommand}, flag.Args(ctx)...)

		return runRemote(ctx, sprite, remoteOptions{args: args})
	}
}
