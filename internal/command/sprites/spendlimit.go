package sprites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"
	sprites "github.com/superfly/sprites-go"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/iostreams"
)

func newSpendLimit() *cobra.Command {
	const (
		short = "Show a Sprite's monthly spend limit"

		long = `Show a Sprite's monthly spend limit and this month's estimated usage before
credits. When the usage reaches the limit, the Sprite stops, and requests to
its URL, exec, console, start and fork are refused until the limit is raised
above the usage or removed, or the UTC month ends. Amounts are at the public
list price. Sprites 2 only.
`
	)

	cmd := newCommand("spend-limit [flags] [sprite-name]", short, long, runLimit)
	setSpriteArgs(cmd, spriteArgsName)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = `  fly sprites spend-limit my-sprite
  fly sprites spend-limit set my-sprite 50
  fly sprites spend-limit remove my-sprite`
	flag.Add(cmd, flag.JSONOutput())

	set := newCommand("set [flags] [sprite-name] <usd>", "Set a Sprite's monthly spend limit",
		"Set the spend limit in dollars, from 0.01 to 1000000, with up to 2 decimals for\ncents. The Sprite stops when this month's usage before credits reaches it.\n",
		runLimitSet)
	setSpriteArgs(set, spriteArgsBeforeLast)
	set.Args = cobra.RangeArgs(1, 2)
	set.Example = `  fly sprites spend-limit set my-sprite 50
  fly sprites spend-limit set my-sprite 0.50`
	flag.Add(set, flag.YesNoop(), flag.JSONOutput())

	remove := newCommand("remove [flags] [sprite-name]", "Remove a Sprite's spend limit",
		"Remove the spend limit. If the limit stopped the Sprite, it can start again with fly sprites start.\n",
		runLimitRemove)
	setSpriteArgs(remove, spriteArgsName)
	remove.Aliases = []string{"clear"}
	remove.Args = cobra.MaximumNArgs(1)
	remove.Example = `  fly sprites spend-limit remove my-sprite`
	flag.Add(remove, flag.YesNoop(), flag.JSONOutput())

	cmd.AddCommand(set, remove)

	return cmd
}

// spendLimit is in US cents, for the current UTC month.
type spendLimit struct {
	AmountCents      *int    `json:"amount_cents"`
	MonthSpendCents  *int    `json:"month_spend_cents"`
	SpendEstimatedAt *string `json:"spend_estimated_at"`
	Reached          bool    `json:"reached"`
	ReachedAt        *string `json:"reached_at"`
}

type limitOutput struct {
	Sprite     string      `json:"sprite"`
	SpendLimit *spendLimit `json:"spend_limit"`
}

func runLimit(ctx context.Context, s *session) error {
	name, err := s.spriteName(ctx, flag.FirstArg(ctx))
	if err != nil {
		return err
	}

	var reply limitOutput
	if err := s.getJSON(ctx, spritePath(name, ""), &reply); err != nil {
		return err
	}

	if reply.SpendLimit == nil {
		return fmt.Errorf("spend limits are not available for Sprite %s", name)
	}

	io := iostreams.FromContext(ctx)
	if jsonOutput(ctx) {
		return writeJSON(io.Out, limitOutput{name, reply.SpendLimit})
	}

	limit, month := reply.SpendLimit.describe(name)
	fmt.Fprintf(io.Out, "Spend limit:  %s\n", limit)

	if month != "" {
		fmt.Fprintf(io.Out, "This month:   %s\n", month)
	}

	if reply.SpendLimit.Reached {
		fmt.Fprintf(io.Out, "To start it now, raise the limit above this month's usage (fly sprites spend-limit set %s <usd>) or remove it (fly sprites spend-limit remove %s).\n", name, name)
	}

	return nil
}

var usdAmount = regexp.MustCompile(`^(\d{1,7})(?:\.(\d{1,2}))?$`)

func runLimitSet(ctx context.Context, s *session) error {
	args := flag.Args(ctx)

	var cents int
	if m := usdAmount.FindStringSubmatch(args[len(args)-1]); m != nil {
		dollars, _ := strconv.Atoi(m[1])
		frac, _ := strconv.Atoi((m[2] + "00")[:2])
		cents = dollars*100 + frac
	}
	if cents < 1 || cents > 100_000_000 {
		return errors.New("the spend limit is an amount in dollars from 0.01 to 1000000, with up to 2 decimals, such as 50 or 0.05")
	}

	var spriteArg string
	if len(args) == 2 {
		spriteArg = args[0]
	}

	amount := usd(cents)

	return changeLimit(ctx, s, spriteArg, map[string]int{"amount_cents": cents},
		"Spend limit set to "+amount+" for Sprite %s. The Sprite is stopped while this month's usage before credits is "+amount+" or more.")
}

func runLimitRemove(ctx context.Context, s *session) error {
	return changeLimit(ctx, s, flag.FirstArg(ctx), nil,
		"Spend limit removed for Sprite %[1]s. If the limit stopped it, it can start again (fly sprites start %[1]s).")
}

func changeLimit(ctx context.Context, s *session, spriteArg string, limit map[string]int, done string) error {
	name, err := s.spriteName(ctx, spriteArg)
	if err != nil {
		return err
	}

	resp, err := s.apiCall(ctx, http.MethodPut, spritePath(name, ""), map[string]any{"spend_limit": limit})
	if err != nil {
		return err
	}
	defer resp.Body.Close() //nolint:errcheck

	var reply limitOutput
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		return err
	}

	io := iostreams.FromContext(ctx)
	if jsonOutput(ctx) {
		return writeJSON(io.Out, limitOutput{name, reply.SpendLimit})
	}

	if limit != nil && reply.SpendLimit != nil && reply.SpendLimit.Reached {
		done += " This month's usage is already at or above it, so the Sprite stays stopped."
	}

	fmt.Fprintf(io.Out, done+"\n", name)

	return nil
}

func (l *spendLimit) describe(name string) (limit, month string) {
	if l.AmountCents == nil {
		return "none. Set one: fly sprites spend-limit set " + name + " <usd>", ""
	}

	month = "usage before credits not estimated yet"
	if l.MonthSpendCents != nil {
		month = usd(*l.MonthSpendCents) + " estimated usage before credits"
	}

	if l.Reached {
		return usd(*l.AmountCents), month + ", reached, Sprite stopped"
	}

	return usd(*l.AmountCents), month + ", not reached"
}

func statusText(status string, stop *sprites.StopReason) string {
	if stop == nil {
		return status
	}

	return "stopped (" + strings.ReplaceAll(stop.Reason, "_", " ") + ")"
}

func usd(cents int) string {
	return fmt.Sprintf("$%s.%02d", humanize.Comma(int64(cents/100)), cents%100)
}
