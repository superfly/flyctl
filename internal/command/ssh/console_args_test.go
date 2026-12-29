package ssh

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestConsoleCommandArguments(t *testing.T) {
	for _, tc := range []struct {
		args  []string
		valid bool
	}{
		{[]string{"server.internal"}, true},
		{[]string{"-C", "echo", "word"}, true},
		{[]string{"-C", "true", "192.0.2.1"}, true},
		{[]string{"-C", "node -e 'console.log(1)'"}, true},
		{[]string{"server.internal", "-C", "true"}, true},
		{[]string{"-C", "true", "fdaa::1"}, true},
		{[]string{"-C", "node", "console.log(1)"}, false},
		{[]string{"-C", "echo", "two", "pieces"}, false},
		{[]string{"console.log(1)", "-C", "node"}, false},
	} {
		cmd := newConsole()
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			require.NoError(t, cmd.ParseFlags(tc.args))
			err := cmd.ValidateArgs(cmd.Flags().Args())
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "one quoted argument")
			}
		})
	}
}
