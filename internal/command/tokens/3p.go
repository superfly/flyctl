package tokens

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/terminal"
	"github.com/superfly/macaroon"
	"github.com/superfly/macaroon/flyio"
)

func new3P() *cobra.Command {
	const (
		short = "Manage third-party (3P) caveats for Fly.io API tokens"
		long  = `Add third-party caveats to a Fly.io API token and work with their
discharge tokens. A token with a third-party caveat only works when it
carries a discharge token from the third-party service named by the
caveat's ` + "`--location`" + ` URL. All subcommands work locally and print their
result to stdout.

The token to change is the one fly is using, normally passed with ` + "`-t`" + `
or ` + "`FLY_API_TOKEN`" + `. Third-party caveats rely on a base64 secret shared
between the third party and the caveat's author. Pass it with
` + "`--secret-file`" + ` or ` + "`TOKEN_3P_SHARED_SECRET`" + ` (preferred) or ` + "`--secret`" + `.

The usual flow is ` + "`add`" + `, then ` + "`ticket`" + `, then ` + "`discharge`" + ` (run by
the third party), then ` + "`add-discharge`" + `.`
		usage = "3p"
	)

	cmd := command.New(usage, short, long, nil)
	cmd.Aliases = []string{"third-party"}

	cmd.AddCommand(
		new3PAdd(),
		new3PTicket(),
		new3PDischarge(),
		new3PAddDischarge(),
	)

	return cmd
}

func getRootToken(ctx context.Context) (*macaroon.Macaroon, error) {
	toks, err := getTokens(ctx)
	if err != nil {
		return nil, err
	}

	// a "token" is actually a little bag full of tokens; we only care about the
	// root "permissions" token, the one our API issued, and not any of the discharge
	// tokens accompanying it

	permMacs, _, _, _, err := macaroon.FindPermissionAndDischargeTokens(toks, flyio.LocationPermission)
	if err != nil {
		return nil, err
	}

	switch len(permMacs) {
	case 0:
		return nil, errors.New("not a fly.io token")
	case 1:
		return permMacs[0], nil
	default:
		return nil, errors.New("multiple fly.io permission tokens")
	}
}

func get3PSharedSecret(ctx context.Context) ([]byte, error) {
	var s64 string

	path := flag.GetString(ctx, "secret-file")
	if path != "" {
		b64, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read shared secret from %s: %w", path, err)
		}

		s64 = string(b64)
	} else {
		s64 = os.Getenv("TOKEN_3P_SHARED_SECRET")
		if s64 == "" {
			s64 = flag.GetString(ctx, "secret")
			if s64 == "" {
				return nil, errors.New("provide third-party shared secret with --secret-file, TOKEN_3P_SHARED_SECRET, or --secret")
			}

			terminal.Warnf("passing secrets with --secret is risky, prefer --secret-file or TOKEN_3P_SHARED_SECRET")
		}
	}

	secret, err := base64.StdEncoding.DecodeString(s64)
	if err == nil && len(secret) != 32 {
		err = errors.New("shared secret should be 32 bytes long (once decoded)")
	}
	if err != nil {
		return nil, fmt.Errorf("decode third-party shared secret: %w", err)
	}

	return secret, nil
}

func new3PAdd() *cobra.Command {
	const (
		short = "Add a third-party caveat"
		long  = `Add a caveat to the current Fly.io API token that requires a discharge
token from the third-party service identified by ` + "`--location`" + ` (a URL),
and print the new token. Requires the shared secret.

Get the caveat's ticket with ` + "`fly tokens 3p ticket`" + `.` + tokenFormatNote
		usage = "add"
	)

	cmd := command.New(usage, short, long, run3PAdd)

	flag.Add(cmd,
		flag.String{
			Name:        "secret",
			Shorthand:   "S",
			Description: "(insecure) base64 shared secret for third-party caveat",
		},
		flag.String{
			Name:        "secret-file",
			Shorthand:   "s",
			Description: "file containing base64 shared secret for third-party caveat",
		},
		flag.String{
			Name:        "location",
			Shorthand:   "l",
			Description: "URL identifying third-party service",
		},
	)

	return cmd
}

func new3PTicket() *cobra.Command {
	const (
		short = "Retrieve the ticket from an existing third-party caveat"
		long  = `Print the base64 ticket for the third-party caveat with the given
` + "`--location`" + ` URL in the current Fly.io API token. Submit the ticket to that
service to get a discharge token, then attach it with
` + "`fly tokens 3p add-discharge`" + `. Fails if the token has no such caveat.`
		usage = "ticket"
	)

	cmd := command.New(usage, short, long, run3PTicket)

	flag.Add(cmd,
		flag.String{
			Name:        "location",
			Shorthand:   "l",
			Description: "URL identifying third-party service",
		},
	)

	return cmd
}

func new3PDischarge() *cobra.Command {
	const (
		short = "Exchange a ticket for the token that discharges a third-party caveat"
		long  = `Generate the discharge token for a third-party caveat from its ticket
(` + "`--ticket`" + `) and print it in base64. This is the third party's side of
the exchange and requires the shared secret and the caveat's ` + "`--location`" + `.

Fails if the ticket contains caveats that the third party must check; those
need to be discharged through the service's API instead.`
		usage = "discharge"
	)

	cmd := command.New(usage, short, long, run3PDischarge)

	flag.Add(cmd,
		flag.String{
			Name:        "secret",
			Shorthand:   "S",
			Description: "(insecure) base64 shared secret for third-party caveat",
		},
		flag.String{
			Name:        "secret-file",
			Shorthand:   "s",
			Description: "file containing base64 shared secret for third-party caveat",
		},
		flag.String{
			Name:        "ticket",
			Description: "Third party caveat ticket",
		},
		flag.String{
			Name:        "location",
			Shorthand:   "l",
			Description: "URL identifying third-party service",
		},
	)

	return cmd
}

func new3PAddDischarge() *cobra.Command {
	const (
		short = "Tack a discharge token onto a Fly.io API token"
		long  = `Append a discharge token (` + "`--discharge`" + `, base64) to the current Fly.io
API token and print the combined token. Use the combined token so the
discharge is sent along with every request.

Get the discharge token from the third-party service by giving it the
caveat's ticket from ` + "`fly tokens 3p ticket`" + `.` + tokenFormatNote
		usage = "add-discharge"
	)

	cmd := command.New(usage, short, long, run3PAddDischarge)

	flag.Add(cmd,
		flag.String{
			Name:        "discharge",
			Shorthand:   "d",
			Description: "Third-party discharge token",
		},
	)

	return cmd
}

func run3PAdd(ctx context.Context) error {
	loc := flag.GetString(ctx, "location")
	if loc == "" {
		return errors.New("provide a --location URL for the third-party caveat")
	}

	secret, err := get3PSharedSecret(ctx)
	if err != nil {
		return err
	}

	m, err := getRootToken(ctx)
	if err != nil {
		return err
	}

	if err := m.Add3P(secret, loc); err != nil {
		return fmt.Errorf("failed to add third-party caveat: %w", err)
	}

	tok, err := m.Encode()
	if err != nil {
		return err
	}

	// get the discharge tokens
	toks, err := getTokens(ctx)
	if err != nil {
		return err
	}

	_, _, _, disToks, err := macaroon.FindPermissionAndDischargeTokens(toks, flyio.LocationPermission)
	if err != nil {
		return err
	}

	toks = append(disToks, tok)

	fmt.Fprintln(iostreams.FromContext(ctx).Out, macaroon.ToAuthorizationHeader(toks...))

	return nil
}

func run3PTicket(ctx context.Context) error {
	loc := flag.GetString(ctx, "location")
	if loc == "" {
		return errors.New("provide a --location URL for the third-party caveat")
	}

	m, err := getRootToken(ctx)
	if err != nil {
		return err
	}

	ticket, err := m.ThirdPartyTicket(loc, nil)
	if err != nil {
		return err
	}

	if len(ticket) == 0 {
		return errors.New("no 3p ticket in token")
	}

	fmt.Fprintln(iostreams.FromContext(ctx).Out, base64.StdEncoding.EncodeToString(ticket))

	return nil
}

func run3PDischarge(ctx context.Context) error {
	loc := flag.GetString(ctx, "location")
	if loc == "" {
		return errors.New("provide a --location URL for the third-party caveat")
	}

	secret, err := get3PSharedSecret(ctx)
	if err != nil {
		return err
	}

	ticket64 := flag.GetString(ctx, "ticket")
	if ticket64 == "" {
		return errors.New("provide a --ticket to discharge")
	}

	ticket, err := base64.StdEncoding.DecodeString(ticket64)
	if err != nil {
		return err
	}

	cavs, dm, err := macaroon.DischargeTicket(secret, loc, ticket)
	if err != nil {
		return err
	}
	if len(cavs) != 0 {
		return errors.New("ticket contains caveats that must be checked; use API to discharge")
	}

	tok, err := dm.Encode()
	if err != nil {
		return err
	}

	fmt.Fprintln(iostreams.FromContext(ctx).Out, base64.StdEncoding.EncodeToString(tok))

	return nil
}

func run3PAddDischarge(ctx context.Context) error {
	toks, err := getTokens(ctx)
	if err != nil {
		return err
	}

	dis64 := flag.GetString(ctx, "discharge")
	if dis64 == "" {
		return errors.New("provide a discharge token with --discharge")
	}

	tok, err := base64.StdEncoding.DecodeString(dis64)
	if err != nil {
		return err
	}

	toks = append(toks, tok)

	fmt.Fprintln(iostreams.FromContext(ctx).Out, macaroon.ToAuthorizationHeader(toks...))

	return nil
}
