package tokens

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/orgs"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagnames"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/spritestate"
	"github.com/superfly/flyctl/iostreams"
)

// spriteTokenEnv supplies a Sprites API token, as for the sprites commands.
const spriteTokenEnv = "SPRITE_TOKEN"

// maxSpritesTTL is the longest validity the Sprites API gives a narrowed
// token: a year.
const maxSpritesTTL = 365 * 24 * time.Hour

// spriteActions are the actions a token may take on a Sprite, which
// --sprite NAME allows when it names none (Sprites.Auth.Action).
var spriteActions = []string{
	"read", "exec", "fs", "console", "checkpoint", "restore", "fork", "start", "stop",
	"destroy", "services", "mailbox", "create", "update", "automations", "proxy",
}

// resolveSpritesOrg returns the organization's slug as the Sprites API
// knows it: --org or FLY_ORG as given, except the "personal" alias, or one
// picked from a list.
func resolveSpritesOrg(ctx context.Context) (string, error) {
	if slug := flag.GetOrg(ctx); slug != "" && slug != "personal" {
		return slug, nil
	}

	org, err := orgs.OrgFromEnvVarOrFirstArgOrSelect(ctx)
	if err != nil {
		return "", err
	}

	if org.RawSlug != "" {
		return org.RawSlug, nil
	}

	return org.Slug, nil
}

const spritesNarrowingHelp = `
Narrowing flags, each of which only takes access away:

  --sprite NAME            only this Sprite, with every action on it; repeat
                           for more. NAME=ACTION[,ACTION...] allows only those
                           actions (read, exec, fs, console, checkpoint,
                           restore, fork, start, stop, destroy, services,
                           mailbox, create, update, automations, proxy)
  --label LABEL            only Sprites with this label; repeatable
  --name-prefix PREFIX     only Sprites whose names start with PREFIX
  --max-sprites N          create at most N Sprites
  --read-only              read Sprites and the organization, change nothing
  --privilege NAME         only these privileges (service.proxy, usage.read,
                           sprite.full_access); repeatable
  --expiry DURATION        expire after DURATION, at most a year (8760h)

The narrowed token cannot mint further tokens.`

// spritesNarrowingFlags are the flags shared by 'fly tokens create sprites'
// and 'fly tokens attenuate'.
func spritesNarrowingFlags() flag.Set {
	return flag.Set{
		flag.StringArray{
			Name:        "sprite",
			Description: "Allow only this Sprite, as NAME or NAME=ACTION[,ACTION...]. Can be repeated",
		},
		flag.StringArray{
			Name:        "label",
			Description: "Allow only Sprites with this label. Can be repeated",
		},
		flag.String{
			Name:        "name-prefix",
			Description: "Allow only Sprites whose names start with this prefix",
		},
		flag.Int{
			Name:        "max-sprites",
			Description: "The most Sprites the token may create",
		},
		flag.Bool{
			Name:        "read-only",
			Description: "Allow only reading Sprites and the organization",
		},
		flag.StringArray{
			Name:        "privilege",
			Description: "Allow only this privilege (service.proxy, usage.read, sprite.full_access). Can be repeated",
		},
	}
}

// spritesOnlyFlags are the narrowing flags only Sprites tokens take; any of
// them makes 'fly tokens attenuate' narrow a Sprites token.
var spritesOnlyFlags = []string{"sprite", "label", "name-prefix", "max-sprites", "read-only", "privilege", "expiry"}

func newSprites() *cobra.Command {
	const (
		short = "Create Sprites API tokens"
		long  = `Create a Sprites API token for one organization, optionally narrowed to
some Sprites or actions, and print it. Use it as ` + "`SPRITE_TOKEN`" + ` for
` + "`fly sprites`" + ` commands, the sprite CLI or the Sprites API.

The token is minted from your Fly.io login and listed in the organization's
Sprites tokens under ` + "`--name`" + `. The printed token is that token narrowed by
the flags below; revoking the named token in the Sprites dashboard revokes it.
Without ` + "`--expiry`" + `, it is valid until revoked.

The organization comes from ` + "`--org`" + ` or ` + "`FLY_ORG`" + `. With neither, you pick one
from a list in a terminal; without a terminal, it's required.
` + spritesNarrowingHelp + `

The token is printed bare, as "fm2_...", with nothing else on stdout; what it
allows is written to stderr. With ` + "`--json`" + `, stdout has the token and its
caveats as the API describes them.`
		usage = "sprites"
	)

	cmd := command.New(usage, short, long, runCreateSprites,
		command.RequireSession,
	)
	cmd.Example = `  fly tokens create sprites --org my-org
  fly tokens create sprites --org my-org --name ci --expiry 720h --label env:ci
  fly tokens create sprites --org my-org --sprite web=read,exec --json`

	flag.Add(cmd,
		flag.JSONOutput(),
		flag.Org(),
		flag.String{
			Name:        "name",
			Shorthand:   "n",
			Description: "Token name",
			Default:     "flyctl Sprites token",
		},
		flag.Duration{
			Name:        "expiry",
			Shorthand:   "x",
			Description: "The duration that the token will be valid, at most a year. Defaults to until revoked",
		},
	)
	flag.Add(cmd, spritesNarrowingFlags()...)

	return cmd
}

// spritesNarrowing reads the narrowing flags.
func spritesNarrowing(ctx context.Context) (spritestate.Narrowing, error) {
	var n spritestate.Narrowing

	if expiry := flag.GetDuration(ctx, "expiry"); flag.IsSpecified(ctx, "expiry") {
		switch {
		case expiry < time.Second:
			return n, errors.New("--expiry must be at least 1s")
		case expiry > maxSpritesTTL:
			return n, errors.New("--expiry can be at most a year (8760h)")
		}

		n.TTL = int64((expiry + time.Second - 1) / time.Second)
	}

	for _, entry := range flag.GetStringArray(ctx, "sprite") {
		name, actions, hasActions := strings.Cut(entry, "=")
		if name == "" || (hasActions && strings.Trim(actions, ",") == "") {
			return n, fmt.Errorf("--sprite takes NAME or NAME=ACTION[,ACTION...], not %q", entry)
		}

		list := spriteActions
		if hasActions {
			list = nil
			for _, a := range strings.Split(actions, ",") {
				if a = strings.TrimSpace(a); a != "" {
					list = append(list, a)
				}
			}
		}

		if n.Sprites == nil {
			n.Sprites = map[string][]string{}
		}
		n.Sprites[name] = appendUnique(n.Sprites[name], list...)
	}

	n.Labels = flag.GetStringArray(ctx, "label")
	n.NamePrefix = flag.GetString(ctx, "name-prefix")

	if flag.IsSpecified(ctx, "max-sprites") {
		max := flag.GetInt(ctx, "max-sprites")
		if max < 0 {
			return n, errors.New("--max-sprites can't be negative")
		}
		n.MaxSprites = &max
	}

	privileges := flag.GetStringArray(ctx, "privilege")
	switch readOnly := flag.GetBool(ctx, "read-only"); {
	case readOnly && len(privileges) > 0:
		return n, errors.New("pass --read-only or --privilege, not both")
	case readOnly:
		n.Privileges = &[]string{}
	case len(privileges) > 0:
		n.Privileges = &privileges
	}

	return n, nil
}

func appendUnique(list []string, values ...string) []string {
	for _, v := range values {
		found := false
		for _, have := range list {
			if have == v {
				found = true
				break
			}
		}
		if !found {
			list = append(list, v)
		}
	}

	return list
}

func runCreateSprites(ctx context.Context) error {
	narrowing, err := spritesNarrowing(ctx)
	if err != nil {
		return err
	}

	flyMacaroon := config.Tokens(ctx).Flaps()
	if flyMacaroon == "" {
		return flyerr.WithSuggestion(
			errors.New("creating a Sprites token needs a Fly.io macaroon token"),
			"Run 'fly auth login', or pass a macaroon token from 'fly tokens create org'.",
		)
	}

	org, err := resolveSpritesOrg(ctx)
	if err != nil {
		return fmt.Errorf("failed retrieving org %w", err)
	}

	apiURL := spritestate.APIURL()
	name := flag.GetString(ctx, "name")

	token, err := spritestate.MintNamedToken(ctx, apiURL, org, flyMacaroon, name)
	if err != nil {
		return fmt.Errorf("failed creating a Sprites token in %s: %w", org, err)
	}

	if !narrowing.Empty() {
		narrowed, err := narrowRoot(ctx, apiURL, org, token, narrowing)
		if err != nil {
			// Don't leave behind a token broader than the one asked for.
			if rerr := spritestate.RevokeToken(context.WithoutCancel(ctx), apiURL, org, flyMacaroon, token); rerr != nil {
				fmt.Fprintf(iostreams.FromContext(ctx).ErrOut,
					"Warning: the Sprites token %q could not be revoked (%v); revoke it in the Sprites dashboard.\n", name, rerr)
			}

			return err
		}
		token = narrowed
	}

	return printSpritesToken(ctx, apiURL, token, fmt.Sprintf("Created Sprites token %q in organization %s", name, org), narrowing, nil)
}

// isSpritesMacaroon reports whether token is a macaroon, which can be
// narrowed, rather than an opaque Sprites 1 token.
func isSpritesMacaroon(token string) bool {
	for _, prefix := range []string{"fm1r_", "fm1a_", "fm2_"} {
		if strings.HasPrefix(token, prefix) {
			return true
		}
	}

	return false
}

// narrowRoot narrows a token just minted in org.
func narrowRoot(ctx context.Context, apiURL, org, token string, n spritestate.Narrowing) (string, error) {
	if !isSpritesMacaroon(token) {
		return "", flyerr.WithSuggestion(
			fmt.Errorf("organization %s issues Sprites 1 tokens, which can't be narrowed", org),
			"Leave out the narrowing flags for an unrestricted token, or switch the organization's new Sprites to Sprites 2 in the dashboard, after which its new tokens can be narrowed.",
		)
	}

	narrowed, err := spritestate.AttenuateToken(ctx, apiURL, token, n)
	if err != nil {
		return "", fmt.Errorf("failed narrowing the Sprites token: %w", err)
	}

	return narrowed, nil
}

// printSpritesToken prints token alone on stdout and what it allows on
// stderr, or with --json both on stdout. expiresAt, if known, is when the
// token expires; otherwise the expiry n sets is shown.
func printSpritesToken(ctx context.Context, apiURL, token, headline string, n spritestate.Narrowing, expiresAt *time.Time) error {
	io := iostreams.FromContext(ctx)

	if config.FromContext(ctx).JSONOutput {
		out := struct {
			Token     string            `json:"token"`
			Caveats   []json.RawMessage `json:"caveats"`
			ExpiresAt *time.Time        `json:"expires_at,omitempty"`
		}{Token: token}

		// The token exists now, so a failure to describe it must not lose it.
		if desc, err := spritestate.DescribeToken(ctx, apiURL, token); err != nil {
			fmt.Fprintf(io.ErrOut, "Warning: could not read the token's caveats: %v\n", err)
		} else {
			out.Caveats, out.ExpiresAt = desc.Caveats, desc.ExpiresAt
		}

		return render.JSON(io.Out, out)
	}

	fmt.Fprintln(io.Out, token)

	fmt.Fprintln(io.ErrOut, headline)
	for _, line := range describeNarrowing(n, expiresAt) {
		fmt.Fprintln(io.ErrOut, "  "+line)
	}

	return nil
}

// describeNarrowing says in words what n allows. expiresAt, if known, is
// when the token expires.
func describeNarrowing(n spritestate.Narrowing, expiresAt *time.Time) []string {
	if n.Empty() && expiresAt == nil {
		return []string{"Access: everything in the organization, until revoked"}
	}

	var lines []string

	if len(n.Sprites) > 0 {
		names := make([]string, 0, len(n.Sprites))
		for name := range n.Sprites {
			names = append(names, name)
		}
		sort.Strings(names)

		for _, name := range names {
			actions := strings.Join(n.Sprites[name], ",")
			if len(n.Sprites[name]) == len(spriteActions) {
				actions = "all actions"
			}
			lines = append(lines, fmt.Sprintf("Sprite: %s (%s)", name, actions))
		}
	}

	if len(n.Labels) > 0 {
		lines = append(lines, "Labels: "+strings.Join(n.Labels, ", "))
	}

	if n.NamePrefix != "" {
		lines = append(lines, "Name prefix: "+n.NamePrefix)
	}

	if n.MaxSprites != nil {
		lines = append(lines, fmt.Sprintf("Max Sprites created: %d", *n.MaxSprites))
	}

	if n.Privileges != nil {
		if len(*n.Privileges) == 0 {
			lines = append(lines, "Privileges: read-only")
		} else {
			lines = append(lines, "Privileges: "+strings.Join(*n.Privileges, ", "))
		}
	}

	switch {
	case expiresAt != nil:
		lines = append(lines, "Expires: "+expiresAt.UTC().Truncate(time.Second).Format(time.RFC3339))
	case n.TTL > 0:
		expires := time.Now().Add(time.Duration(n.TTL) * time.Second).UTC().Truncate(time.Second)
		lines = append(lines, "Expires: "+expires.Format(time.RFC3339))
	default:
		lines = append(lines, "Expires: when revoked")
	}

	return lines
}

// usesSpritesFlags reports whether any Sprites narrowing flag was given.
func usesSpritesFlags(ctx context.Context) bool {
	for _, name := range spritesOnlyFlags {
		if flag.IsSpecified(ctx, name) {
			return true
		}
	}

	return false
}

// runAttenuateSprites narrows the Sprites token from SPRITE_TOKEN or
// --access-token through the Sprites API.
func runAttenuateSprites(ctx context.Context) error {
	if flag.GetString(ctx, "file") != "" {
		return errors.New("--file takes Fly.io caveats; narrow a Sprites token with the narrowing flags alone")
	}

	narrowing, err := spritesNarrowing(ctx)
	if err != nil {
		return err
	}

	token := strings.TrimSpace(os.Getenv(spriteTokenEnv))
	given := strings.TrimSpace(flag.GetString(ctx, flagnames.AccessToken))
	switch {
	case token == "":
		token = given
	case given != "" && given != token:
		// As in fly sprites, the Sprites token wins; say so, since the
		// narrowed copy is of a different token than -t names.
		fmt.Fprintf(iostreams.FromContext(ctx).ErrOut,
			"Warning: --access-token is ignored because %s is set; narrowing that token instead.\n", spriteTokenEnv)
	}
	if token == "" {
		return flyerr.WithSuggestion(
			errors.New("no Sprites token to narrow"),
			"Set "+spriteTokenEnv+" to the token, or pass it with --access-token (-t).",
		)
	}

	apiURL := spritestate.APIURL()

	narrowed, err := spritestate.AttenuateToken(ctx, apiURL, token, narrowing)
	if err != nil {
		return fmt.Errorf("failed narrowing the Sprites token: %w", err)
	}

	// The narrowed token keeps the expiry of the token it narrows, which only
	// the API knows. Not knowing it, the expiry the flags set is shown.
	var expiresAt *time.Time
	if !config.FromContext(ctx).JSONOutput {
		if desc, err := spritestate.DescribeToken(ctx, apiURL, narrowed); err == nil {
			expiresAt = desc.ExpiresAt
		}
	}

	return printSpritesToken(ctx, apiURL, narrowed, "Narrowed the Sprites token", narrowing, expiresAt)
}
