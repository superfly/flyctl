package root

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestDeprecatedFlagsKeepStdoutClean(t *testing.T) {
	for _, tc := range []struct {
		path []string
		args []string
		flag string
	}{
		{[]string{"status"}, []string{"--all", "--json"}, "all"},
		{[]string{"status"}, []string{"--deployment", "--json"}, "deployment"},
		{[]string{"tokens", "debug"}, []string{"--file", "ignored"}, "file"},
		{[]string{"tokens", "debug"}, []string{"-f", "ignored"}, "file"},
		{[]string{"ssh", "sftp", "find"}, []string{"--tty"}, "tty"},
		{[]string{"deploy"}, []string{"--now"}, "now"},
		{[]string{"machine", "create"}, []string{"nginx", "--detach"}, "detach"},
		{[]string{"machine", "update"}, []string{"--detach"}, "detach"},
		{[]string{"machine", "restart"}, []string{"--force"}, "force"},
		{[]string{"postgres", "config", "update"}, []string{"--detach"}, "detach"},
		{[]string{"postgres", "backup", "restore"}, []string{"restored-app", "--detach"}, "detach"},
	} {
		t.Run(strings.Join(append(append([]string{}, tc.path...), tc.args...), " "), func(t *testing.T) {
			root := New()
			cmd, _, err := root.Find(tc.path)
			require.NoError(t, err)
			// Keep production flag parsing and CLI writer wiring; replace only
			// the runner so the test doesn't need authentication or a real app.
			cmd.RunE = func(cmd *cobra.Command, _ []string) error {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), `{"ok":true}`)
				return err
			}
			var stdout, stderr bytes.Buffer
			root.SetOut(&stdout)
			root.SetErr(&stderr)
			root.SetArgs(append(append([]string{}, tc.path...), tc.args...))

			_, err = ExecuteContextC(context.Background(), root)
			require.NoError(t, err)
			require.True(t, json.Valid(stdout.Bytes()), "stdout: %s", &stdout)
			require.Equal(t, "{\"ok\":true}\n", stdout.String())
			f := cmd.Flags().Lookup(tc.flag)
			require.True(t, f.Changed, "deprecated flags must still be accepted")
			require.Equal(t, fmt.Sprintf("Flag --%s has been deprecated, %s\n", f.Name, f.Deprecated), stderr.String())
		})
	}
}
