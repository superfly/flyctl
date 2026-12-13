package sprites

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

func newConnectors() *cobra.Command {
	const (
		short = "Find third-party API connectors a sprite can use"

		long = `Find the third-party API connectors a sprite can use without an API key.

Connectors call third-party APIs with credentials the organization holds, so
the sprite never sees them. The connector gateway answers for the sprite
that calls it, so these commands run sprite-env in the target sprite. They
print a summary by default; with --json they print sprite-env's JSON
unchanged, for scripts and agents. The list has three buckets:

  connections   connectors the sprite may use (gateway_base_url for HTTP)
  restricted    connectors the sprite's access policy denies (manage_url,
                access_reason)
  available     providers that can be set up from the dashboard, including
                ones already connected (setup_url for a person)

Run 'find' before asking anyone for an API key or token. Agents should pass
--json.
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

		long = `List the connectors the sprite can see, in one table per bucket. With --json,
print the connector gateway's list for the sprite, GET <gateway>/v1/gateway/list,
as returned.

If the gateway fails, its response body is printed on stderr and the
command exits 1.
`
	)

	cmd := newCommand("list [flags]", short, long, runConnectors("list"))
	cmd.Args = cobra.NoArgs
	cmd.SilenceUsage = true
	cmd.Aliases = []string{"ls"}
	cmd.Example = `  fly sprites connectors list
  fly sprites connectors list -s my-sprite --json | jq '.connections[].provider'`

	flag.Add(cmd, flag.JSONOutput())

	return cmd
}

func newConnectorsFind() *cobra.Command {
	const (
		short = "Find the connector for a service, host or URL"

		long = `Match a service name, keyword, host or URL against the connectors the sprite
can see, and print the best match, what to do next, and the runner-up
candidates. With --json, print sprite-env's result as JSON.

The JSON result has a "match" of connected, restricted, available, unsupported or
none, the matching "connector", up to 5 runner-up "candidates", and a
"next_step" to act on or relay. A connected HTTP connector is called at its
gateway_base_url without an Authorization header: the gateway attaches the
credential. For its request paths, see its usage_snippet or the provider's
examples at GET <gateway>/v1/gateway/list?provider=<provider>.

Quote a query that has more than one word. Exits 1 on errors, including a
gateway response that is not a connector list.
`
	)

	cmd := newCommand("find [flags] <service or host>", short, long, runConnectors("find"))
	cmd.SilenceUsage = true
	cmd.Aliases = []string{"search"}
	cmd.Example = `  fly sprites connectors find grafana
  fly sprites connectors find "hugging face"
  fly sprites connectors find https://api.github.com/repos/acme/web/issues
  fly sprites connectors find slack -s my-sprite --json | jq -r .next_step`
	cmd.Args = func(_ *cobra.Command, args []string) error {
		switch {
		case len(args) == 0 || strings.TrimSpace(args[0]) == "":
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

// runConnectors runs `sprite-env connectors <subcommand>` in the target
// sprite. The gateway identifies the sprite by where the request comes from,
// so only the sprite can ask for its connectors. With --json its output is
// passed through as is; otherwise it is rendered for a person. Its stderr and
// exit status, such as 1 when the gateway fails, are passed through either
// way, except from a sprite-env too old to have the command, which gets a
// plain error instead.
func runConnectors(subcommand string) runner {
	return func(ctx context.Context, s *session) error {
		sprite, err := s.sprite(ctx, "")
		if err != nil {
			return err
		}

		args := append([]string{"/.sprite/bin/sprite-env", "connectors", subcommand}, flag.Args(ctx)...)
		asJSON := flag.GetBool(ctx, "json")

		// Capture stdout to render it. Stderr still streams, except that an
		// old sprite-env's complaint about the command is held back.
		ios := iostreams.FromContext(ctx)
		captured := *ios
		var out bytes.Buffer
		captured.Out = &out
		stderr := &oldSpriteEnvFilter{w: ios.ErrOut}
		captured.ErrOut = stderr

		err = runRemote(iostreams.NewContext(ctx, &captured), sprite, remoteOptions{args: args})
		stderr.flush()

		if err != nil {
			if stderr.matched {
				return fmt.Errorf("connectors is not available for sprite %s yet: its sprite-env has no connectors command", sprite.Name())
			}

			// With --json, stdout is passed through as is. Otherwise keep it
			// for the rendered result; anything sprite-env printed there
			// before failing is a diagnostic.
			if asJSON {
				_, _ = ios.Out.Write(out.Bytes())
			} else {
				_, _ = ios.ErrOut.Write(out.Bytes())
			}

			return err
		}

		switch {
		case asJSON:
			_, err := ios.Out.Write(out.Bytes())
			return err
		case subcommand == "find":
			return renderConnectorMatch(ios.Out, out.Bytes())
		default:
			return renderConnectorList(ios.Out, out.Bytes())
		}
	}
}

// oldSpriteEnvMessage starts what a sprite-env from before the connectors
// command prints for it: "error: unknown command: connectors (try
// 'sprite-env help')".
const oldSpriteEnvMessage = "error: unknown command: connectors"

// oldSpriteEnvFilter passes stderr through to w, except that it holds back
// the start of it until it can tell whether it is oldSpriteEnvMessage, and
// drops it all if so. matched reports that it was.
type oldSpriteEnvFilter struct {
	w       io.Writer
	buf     []byte
	decided bool
	matched bool
}

// Write passes p to w once the start of stderr is known not to be
// oldSpriteEnvMessage.
func (f *oldSpriteEnvFilter) Write(p []byte) (int, error) {
	if f.decided {
		if f.matched {
			return len(p), nil
		}

		return f.w.Write(p)
	}

	f.buf = append(f.buf, p...)
	if len(f.buf) < len(oldSpriteEnvMessage) && !bytes.ContainsRune(f.buf, '\n') {
		return len(p), nil
	}

	f.decided = true
	f.matched = bytes.HasPrefix(f.buf, []byte(oldSpriteEnvMessage))

	if f.matched {
		return len(p), nil
	}

	_, err := f.w.Write(f.buf)
	f.buf = nil

	return len(p), err
}

// flush writes any short stderr still held back.
func (f *oldSpriteEnvFilter) flush() {
	if !f.decided && len(f.buf) > 0 {
		_, _ = f.w.Write(f.buf)
	}

	f.decided = true
	f.buf = nil
}

// connectorEntry holds the fields of a gateway list entry shown to a person.
type connectorEntry struct {
	ID             string `json:"id"`
	Provider       string `json:"provider"`
	DisplayName    string `json:"display_name"`
	GatewayBaseURL string `json:"gateway_base_url"`
	AccessReason   string `json:"access_reason"`
	ManageURL      string `json:"manage_url"`
	SetupURL       string `json:"setup_url"`
}

// printable replaces control characters, such as ANSI escapes and newlines,
// so text from the gateway, like a connection's display name, can't rewrite
// the terminal or add lines that look like ours.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '\uFFFD'
		}

		return r
	}, s)
}

// name is the entry's display name, with its provider when they differ.
func (c connectorEntry) name() string {
	switch {
	case c.DisplayName == "":
		return printable(c.Provider)
	case c.Provider == "" || c.Provider == c.DisplayName:
		return printable(c.DisplayName)
	default:
		return printable(fmt.Sprintf("%s (%s)", c.DisplayName, c.Provider))
	}
}

func orDash(v string) string {
	if v == "" {
		return "-"
	}

	return printable(v)
}

func renderConnectorList(w io.Writer, data []byte) error {
	var list struct {
		Connections *[]connectorEntry `json:"connections"`
		Restricted  []connectorEntry  `json:"restricted"`
		Available   *[]connectorEntry `json:"available"`
	}

	// Like sprite-env's own check: connections and available are required,
	// restricted is missing on older platforms. Anything else, such as an
	// error body, must not read as an empty list.
	err := json.Unmarshal(data, &list)
	if err == nil && (list.Connections == nil || list.Available == nil) {
		err = errors.New("connections or available is missing")
	}
	if err != nil {
		return fmt.Errorf("the gateway did not return a connector list: %w", err)
	}

	table := func(title, empty string, entries []connectorEntry, row func(connectorEntry) []string, cols ...string) error {
		if len(entries) == 0 {
			fmt.Fprintf(w, "%s: %s\n\n", title, empty)
			return nil
		}

		rows := make([][]string, len(entries))
		for i, e := range entries {
			rows[i] = row(e)
		}

		return render.Table(w, title, rows, cols...)
	}

	if err := table("Connected", "none", *list.Connections, func(e connectorEntry) []string {
		return []string{e.name(), orDash(e.ID), orDash(e.GatewayBaseURL)}
	}, "Name", "ID", "Gateway URL"); err != nil {
		return err
	}

	if err := table("Restricted", "none", list.Restricted, func(e connectorEntry) []string {
		return []string{e.name(), orDash(e.ID), orDash(e.AccessReason), orDash(e.ManageURL)}
	}, "Name", "ID", "Reason", "Allow At"); err != nil {
		return err
	}

	return table("Available to set up", "none", *list.Available, func(e connectorEntry) []string {
		return []string{e.name(), orDash(e.SetupURL)}
	}, "Name", "Set Up At")
}

func renderConnectorMatch(w io.Writer, data []byte) error {
	type candidate struct {
		Match     string          `json:"match"`
		Connector *connectorEntry `json:"connector"`
	}

	var result struct {
		Query      string          `json:"query"`
		Match      string          `json:"match"`
		Connector  *connectorEntry `json:"connector"`
		Candidates []candidate     `json:"candidates"`
		NextStep   string          `json:"next_step"`
	}
	err := json.Unmarshal(data, &result)
	if err == nil && result.Match == "" {
		err = errors.New("it has no match")
	}
	if err != nil {
		return fmt.Errorf("could not read the match sprite-env returned: %w", err)
	}

	fmt.Fprintf(w, "Match:      %s\n", printable(result.Match))

	if c := result.Connector; c != nil {
		fmt.Fprintf(w, "Connector:  %s\n", c.name())
		if c.ID != "" {
			fmt.Fprintf(w, "ID:         %s\n", printable(c.ID))
		}
		if c.GatewayBaseURL != "" {
			fmt.Fprintf(w, "Gateway:    %s\n", printable(c.GatewayBaseURL))
		}
	}

	if result.NextStep != "" {
		fmt.Fprintf(w, "Next step:  %s\n", printable(result.NextStep))
	}

	var rows [][]string
	for _, c := range result.Candidates {
		if c.Connector != nil {
			rows = append(rows, []string{printable(c.Match), c.Connector.name(), orDash(c.Connector.ID)})
		}
	}

	if len(rows) == 0 {
		return nil
	}

	fmt.Fprintln(w)

	return render.Table(w, "Other candidates", rows, "Match", "Name", "ID")
}
