package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/iostreams"
)

// Usage errors keep stdout empty, so a script or agent parsing it never gets
// the usage block, and end with one line pointing at --help on stderr.
func TestUsageErrorsStayOffStdout(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	fly := filepath.Base(executable)

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"status", "--bogus"}, "Error: unknown flag: --bogus\nRun '" + fly + " status --help' for usage.\n"},
		{[]string{"status", "extra"}, "Error: unknown command \"extra\" for \"" + fly + " status\"\nRun '" + fly + " status --help' for usage.\n"},
		{[]string{"secrets", "set"}, "Error: requires at least 1 arg(s), only received 0\nRun '" + fly + " secrets set --help' for usage.\n"},
		{[]string{"bogus-command"}, "Error: unknown command \"bogus-command\" for \"" + fly + "\"\nRun '" + fly + " --help' for usage.\n"},
	} {
		t.Run(tc.args[0]+" "+tc.args[len(tc.args)-1], func(t *testing.T) {
			t.Setenv("FLY_CONFIG_DIR", t.TempDir())
			ios, _, stdout, stderr := iostreams.Test()

			assert.Equal(t, 1, Run(context.Background(), ios, tc.args...))
			assert.Empty(t, stdout.String())
			assert.Equal(t, tc.want, stderr.String())
		})
	}
}

// A person at a terminal still gets the whole usage block, on stderr.
func TestUsageErrorAtTerminalPrintsUsage(t *testing.T) {
	t.Setenv("FLY_CONFIG_DIR", t.TempDir())
	ios, _, stdout, stderr := iostreams.Test()
	ios.SetStderrTTY(true)

	assert.Equal(t, 1, Run(context.Background(), ios, "status", "--bogus"))
	assert.Empty(t, stdout.String())
	assert.Contains(t, stderr.String(), "Error: unknown flag: --bogus\n")
	assert.Contains(t, stderr.String(), "Usage:\n")
	assert.NotContains(t, stderr.String(), "for usage.")
}

func TestJSONFlagOnCommandWithoutJSON(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	fly := filepath.Base(executable)

	for _, arg := range []string{"-j", "--json"} {
		t.Run(arg, func(t *testing.T) {
			t.Setenv("FLY_CONFIG_DIR", t.TempDir())
			ios, _, stdout, stderr := iostreams.Test()

			assert.Equal(t, 1, Run(context.Background(), ios, "deploy", arg))
			assert.Empty(t, stdout.String())
			assert.Contains(t, stderr.String(), "("+fly+" deploy has no JSON output)\n")
			assert.Contains(t, stderr.String(), "Run it without --json or -j. Run '"+fly+" deploy --help' for its flags.\n")
			assert.NotContains(t, stderr.String(), "for usage.")
		})
	}
}
