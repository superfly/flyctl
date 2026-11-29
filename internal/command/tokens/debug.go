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
or ` + "`FLY_API_TOKEN`" + `, unless you pass ` + "`--file`" + ` to read one from a file
(or ` + "`-`" + ` for standard input). See https://github.com/superfly/macaroon for details
on Fly.io macaroon tokens.`
		usage = "debug"
	)

	cmd := command.New(usage, short, long, runDebug)

	flag.Add(cmd,
		flag.String{
			Name:        "file",
			Shorthand:   "f",
			Description: "Read the token to decode from this file, or from stdin with -",
		},
	)

	return cmd
}

func runDebug(ctx context.Context) error {
	toks, err := debugTokens(ctx)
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

// debugTokens returns the tokens to decode: from --file when it's set,
// otherwise the token fly is using.
func debugTokens(ctx context.Context) ([][]byte, error) {
	path := flag.GetString(ctx, "file")
	if path == "" {
		return getTokens(ctx)
	}

	var (
		data []byte
		err  error
	)
	if path == "-" {
		data, err = io.ReadAll(iostreams.FromContext(ctx).In)
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, fmt.Errorf("can't read token: %w", err)
	}

	toks, err := macaroon.Parse(strings.TrimSpace(string(data)))
	if err != nil {
		return nil, fmt.Errorf("unable to parse token from %s: %w", path, err)
	}

	return toks, nil
}
