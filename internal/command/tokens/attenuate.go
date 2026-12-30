package tokens

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagnames"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/macaroon"
	"github.com/superfly/macaroon/flyio"
)

func newAttenuate() *cobra.Command {
	const (
		short = "Restrict a Fly.io API token by adding caveats"
		long  = `Restrict a Fly.io API token by appending caveats to it, and print the new
token. The original token keeps working; the new one can do only what both
the original and the caveats allow. For a Fly.io token this happens locally,
with no API call.

The token to restrict is the one fly is using, normally passed with ` + "`-t`" + `
or ` + "`FLY_API_TOKEN`" + `. Caveats are a JSON-encoded caveat set read from
` + "`--file`" + ` or standard input. See
https://docs.fly.io/security/token-caveats for every type of caveat and its
options, with examples.` + tokenFormatNote + `

To narrow a Sprites API token instead, pass any of the Sprites narrowing
flags. The token comes from ` + "`SPRITE_TOKEN`" + `, or else ` + "`--access-token`" + `
(` + "`-t`" + `), and the Sprites API narrows it, since Sprite names resolve to
ids there; like a Fly.io token's caveats, the narrower copy is revoked with
the original. It is printed bare, as "fm2_...", with what it allows on
stderr, or with ` + "`--json`" + ` as its token and caveats. With ` + "`--json`" + `, a
Fly.io token is printed as {"token": "..."}; FLY_JSON alone leaves it bare.
` + spritesNarrowingHelp
		usage = "attenuate"
	)

	cmd := command.New(usage, short, long, runAttenuate)

	flag.Add(cmd,
		flag.String{
			Name:        "file",
			Shorthand:   "f",
			Description: "Filename to read caveats from. Defaults to stdin",
		},
		flag.String{
			Name:        "location",
			Shorthand:   "l",
			Description: "Location identifier of macaroons to attenuate",
			Default:     flyio.LocationPermission,
			Hidden:      true,
		},
		flag.JSONOutput(),
		flag.Duration{
			Name:        "expiry",
			Shorthand:   "x",
			Description: "Sprites tokens: the duration that the token will be valid, at most a year",
		},
	)
	flag.Add(cmd, spritesNarrowingFlags()...)

	return cmd
}

func runAttenuate(ctx context.Context) error {
	if usesSpritesFlags(ctx) {
		return runAttenuateSprites(ctx)
	}

	macs, _, _, disToks, err := getPermissionAndDischargeTokens(ctx)
	if err != nil {
		return err
	}

	cavs, err := getCaveats(ctx)
	if err != nil {
		return err
	}

	for _, m := range macs {
		if err := m.Add(cavs.Caveats...); err != nil {
			return fmt.Errorf("unable to attenuate macaroon: %w", err)
		}
	}

	token, err := encodeToken(macs, nil, nil, disToks)
	if err != nil {
		return err
	}

	// Only an explicit --json: FLY_JSON set for other commands has always
	// left a Fly.io token printed bare, and scripts read it that way.
	out := iostreams.FromContext(ctx).Out
	if !flag.IsSpecified(ctx, flagnames.JSONOutput) {
		fmt.Fprintln(out, token)
		return nil
	}

	return render.JSON(out, struct {
		Token string `json:"token"`
	}{token})
}

func getPermissionAndDischargeTokens(ctx context.Context) ([]*macaroon.Macaroon, [][]byte, []*macaroon.Macaroon, [][]byte, error) {
	toks, err := getTokens(ctx)
	if err != nil {
		return nil, nil, nil, nil, err
	}

	location := flag.GetString(ctx, "location")
	macs, macToks, diss, disToks, err := macaroon.FindPermissionAndDischargeTokens(toks, location)
	switch {
	case err != nil:
		return nil, nil, nil, nil, fmt.Errorf("unable to decode token: %w", err)
	case len(macs) == 0:
		return nil, nil, nil, nil, fmt.Errorf("no %s permission tokens found", location)
	}

	return macs, macToks, diss, disToks, nil
}

func getTokens(ctx context.Context) ([][]byte, error) {
	token := config.Tokens(ctx).MacaroonsOnly().All()

	if token == "" {
		return nil, errors.New("pass a macaroon token (e.g. from `fly tokens deploy`) as the -t argument or in FLY_API_TOKEN")
	}

	toks, err := macaroon.Parse(token)
	switch {
	case errors.Is(err, macaroon.ErrUnrecognizedToken):
		return nil, fmt.Errorf("unable to parse token: %w", err)
	}

	return toks, nil
}

func getCaveats(ctx context.Context) (*macaroon.CaveatSet, error) {
	streams := iostreams.FromContext(ctx)
	f := streams.In
	if path := flag.GetString(ctx, "file"); path != "" {
		var err error
		if f, err = os.Open(path); err != nil {
			return nil, fmt.Errorf("unable to open file `%s`: %w", path, err)
		}
		defer f.Close()
	} else if streams.IsStdinTTY() {
		fmt.Fprintln(streams.ErrOut, "Reading caveats from stdin; press Ctrl+D to exit.")
	}

	dec := json.NewDecoder(f)
	cavs := macaroon.NewCaveatSet()

	if err := dec.Decode(cavs); err != nil {
		return nil, fmt.Errorf("unable to decode caveats: %w", err)
	}

	return cavs, nil
}

// encodeToken encodes the macaroons and discharges as one token, in the
// Authorization header form. Don't pass duplicates in macs/macToks and
// diss/disToks.
func encodeToken(macs []*macaroon.Macaroon, macToks [][]byte, diss []*macaroon.Macaroon, disToks [][]byte) (string, error) {
	for _, m := range macs {
		mt, err := m.Encode()
		if err != nil {
			return "", fmt.Errorf("unable to encode macaroon: %w", err)
		}
		macToks = append(macToks, mt)
	}
	for _, d := range diss {
		dt, err := d.Encode()
		if err != nil {
			return "", fmt.Errorf("unable to encode macaroon: %w", err)
		}
		disToks = append(disToks, dt)
	}

	return macaroon.ToAuthorizationHeader(append(macToks, disToks...)...), nil
}
