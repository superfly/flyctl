package tokens

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/macaroon"
)

func newDebug() *cobra.Command {
	const (
		short = "Decode and print a Fly.io API token"
		long  = `Decode a Fly.io API token and print its contents, including caveats, as
JSON. This happens locally, with no API call.

The token to decode is the one fly is using, normally passed with ` + "`-t`" + `
or ` + "`FLY_API_TOKEN`" + `. See https://github.com/superfly/macaroon for details
on Fly.io macaroon tokens.

Pipe a complete FlyV1 token to ` + "`fly tokens debug --check-stdin`" + ` to check
its format locally. This reads only stdin and ignores surrounding whitespace.
It exits silently with status 0 if every segment decodes, or prints an error
and exits with a nonzero status on failure.

This check cannot detect expiration, revocation, insufficient scope, or a
missing segment if the remaining segments still decode.`
		usage = "debug"
	)

	cmd := command.New(usage, short, long, runDebug)

	flag.Add(cmd,
		flag.Bool{
			Name:        "check-stdin",
			Description: "Check the format of a FlyV1 token from stdin without printing it",
		},
		flag.String{
			Name:        "file",
			Shorthand:   "f",
			Description: "Filename to read caveats from. Defaults to stdin",
		},
	)

	_ = cmd.Flags().MarkDeprecated("file", "it is ignored")

	return cmd
}

func runDebug(ctx context.Context) error {
	if flag.GetBool(ctx, "check-stdin") {
		return checkToken(iostreams.FromContext(ctx).In)
	}

	toks, err := getTokens(ctx)
	if err != nil {
		return err
	}

	macs := make([]*macaroon.Macaroon, 0, len(toks))

	for i, tok := range toks {
		m, err := macaroon.Decode(tok)
		if err != nil {
			fmt.Fprintf(os.Stderr, "unable to decode token at position %d: %s\n", i, err)

			continue
		}
		macs = append(macs, m)
	}

	// encode to buffer to avoid failing halfway through
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(macs); err != nil {
		return fmt.Errorf("unable to encode tokens: %w", err)
	}
	fmt.Println(buf.String())

	return nil
}

func checkToken(in io.Reader) error {
	data, err := io.ReadAll(in)
	if err != nil {
		return fmt.Errorf("unable to read token from stdin: recopy the complete token and try again")
	}

	body, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "FlyV1 ")
	if !ok {
		return fmt.Errorf("expected a FlyV1 token on stdin: recopy the complete token")
	}

	// Parse separately so a skipped or malformed segment can be identified
	// without exposing the token or the decoder's error.
	for i, segment := range strings.Split(body, ",") {
		if !validMacaroonSegment(segment) {
			return fmt.Errorf("invalid macaroon segment %d: recopy the complete token", i+1)
		}
	}

	return nil
}

func validMacaroonSegment(segment string) bool {
	payload, ok := strings.CutPrefix(segment, "fm2_")
	if !ok || payload == "" || strings.ContainsAny(payload, " \t\r\n") {
		return false
	}
	raw, err := macaroon.Parse("FlyV1 " + segment)
	if err != nil || len(raw) != 1 {
		return false
	}
	_, err = macaroon.Decode(raw[0])

	return err == nil
}
