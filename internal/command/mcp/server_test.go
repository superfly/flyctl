package mcp

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Calls written before use-zstd was removed must keep working: the argument
// is accepted but dropped, and doesn't reach the flyctl command line.
func TestToolArgsAcceptsDeprecatedArguments(t *testing.T) {
	for _, cmd := range COMMANDS {
		if cmd.ToolName != "fly-machine-create" && cmd.ToolName != "fly-machine-run" {
			continue
		}
		t.Run(cmd.ToolName, func(t *testing.T) {
			require.True(t, cmd.ToolArgs["use-zstd"].Deprecated)

			call := map[string]any{
				"app":      "myapp",
				"image":    "nginx",
				"use-zstd": true,
			}
			if _, ok := cmd.ToolArgs["command"]; ok {
				call["command"] = "nginx"
			}
			args, err := toolArgs(cmd, call)
			require.NoError(t, err)
			require.NotContains(t, args, "use-zstd")

			cmdArgs, err := cmd.Builder(args)
			require.NoError(t, err)
			require.NotContains(t, cmdArgs, "--use-zstd")

			_, err = toolArgs(cmd, map[string]any{
				"app":     "myapp",
				"image":   "nginx",
				"no-such": true,
			})
			require.ErrorContains(t, err, "unknown argument no-such")
		})
	}
}

// A deprecated argument can't be required or have a default, since it is
// never passed on.
func TestDeprecatedToolArgumentsAreOptional(t *testing.T) {
	for _, cmd := range COMMANDS {
		for name, arg := range cmd.ToolArgs {
			if arg.Deprecated {
				require.False(t, arg.Required, "%s %s", cmd.ToolName, name)
				require.Empty(t, arg.Default, "%s %s", cmd.ToolName, name)
			}
		}
	}
}
