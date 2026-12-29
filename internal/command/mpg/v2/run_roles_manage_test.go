package cmdv2

import (
	"bytes"
	"context"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/iostreams"
)

// manageTestContext has the flags of the role and access commands, and no
// terminal.
func manageTestContext(t *testing.T, jsonOutput bool) (context.Context, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()

	io, _, stdout, stderr := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), io)
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: jsonOutput})
	flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
	for _, name := range []string{"role", "username", "member", "database", "schema", "level"} {
		flags.String(name, "", "")
	}
	flags.Bool("yes", false, "")

	return flagctx.NewContext(ctx, flags), stdout, stderr
}

func setFlags(t *testing.T, ctx context.Context, flags map[string]string) {
	t.Helper()
	for name, value := range flags {
		require.NoError(t, flag.SetString(ctx, name, value))
	}
}

func requireTypedError(t *testing.T, err error, message string) {
	t.Helper()
	require.EqualError(t, err, message)
	require.ErrorIs(t, err, prompt.ErrNonInteractive)
}

func TestCheckRequiredFlags(t *testing.T) {
	for _, tt := range []struct {
		name       string
		jsonOutput bool
		flags      map[string]string
		want       string
	}{
		{name: "all given", flags: map[string]string{"role": "analytics", "member": "alice"}},
		{name: "no terminal", want: "role must be specified with --role flag when not running interactively"},
		{name: "json", jsonOutput: true, want: "role must be specified with --role flag when using --json"},
		{name: "the second is missing", flags: map[string]string{"role": "analytics"}, want: "member must be specified with --member flag when not running interactively"},
		{name: "the second is missing with json", jsonOutput: true, flags: map[string]string{"role": "analytics"}, want: "member must be specified with --member flag when using --json"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _, _ := manageTestContext(t, tt.jsonOutput)
			setFlags(t, ctx, tt.flags)

			err := CheckRequiredFlags(ctx, "role", "member")
			if tt.want == "" {
				require.NoError(t, err)

				return
			}
			requireTypedError(t, err, tt.want)
		})
	}
}
