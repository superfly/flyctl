package tokens

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/macaroon"
	"github.com/superfly/macaroon/flyio"
	"github.com/superfly/macaroon/resset"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/iostreams"
)

// A comma inside a command must not split it into two allowed commands.
func TestCommandCaveatKeepsCommas(t *testing.T) {
	cmd := newMachineExec()
	require.NoError(t, cmd.ParseFlags([]string{
		"--command", "sh -c 'x,y'",
		"--command", "ls",
		"--command-prefix", "echo a,b",
	}))
	cav, err := getCommandCaveat(flag.NewContext(t.Context(), cmd.Flags()))
	require.NoError(t, err)

	ifPresent, ok := cav.(*resset.IfPresent)
	require.True(t, ok, "got %T", cav)
	cmds := macaroon.GetCaveats[*flyio.Commands](ifPresent.Ifs)
	require.Len(t, cmds, 1)

	require.Equal(t, &flyio.Commands{
		{Args: []string{"sh", "-c", "x,y"}, Exact: true},
		{Args: []string{"ls"}, Exact: true},
		{Args: []string{"echo", "a,b"}, Exact: false},
	}, cmds[0])
}

func TestDebugReadsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token.txt")
	require.NoError(t, os.WriteFile(path, []byte(permissionToken(t)+"\n"), 0o600))

	for _, tc := range []struct {
		name, file string
		stdin      string
	}{
		{"file", path, ""},
		{"stdin", "-", permissionToken(t)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newDebug()
			require.NoError(t, cmd.ParseFlags([]string{"--file", tc.file}))
			ios, in, _, _ := iostreams.Test()
			in.WriteString(tc.stdin)
			ctx := iostreams.NewContext(flag.NewContext(t.Context(), cmd.Flags()), ios)

			toks, err := debugTokens(ctx)
			require.NoError(t, err)
			require.Len(t, toks, 1)
		})
	}

	cmd := newDebug()
	require.NoError(t, cmd.ParseFlags([]string{"--file", filepath.Join(t.TempDir(), "missing")}))
	_, err := debugTokens(flag.NewContext(t.Context(), cmd.Flags()))
	require.ErrorContains(t, err, "can't read token")
}
