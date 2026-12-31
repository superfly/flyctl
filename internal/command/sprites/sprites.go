// Package sprites implements the `fly sprites` commands, which manage Sprites:
// persistent, hardware-isolated Linux environments. The commands mirror the
// standalone sprite CLI and share its .sprite file, so a directory set up with
// either tool works with both.
package sprites

import (
	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/command"
)

func New() *cobra.Command {
	const (
		short = "Manage Sprites: persistent Linux environments for development and agents"

		long = `Manage Sprites: persistent, hardware-isolated Linux environments.

A sprite has its own filesystem, URL, services and network policy. It pauses
when idle and resumes on demand, and its filesystem can be checkpointed and
restored.

Use --sprite <name> (-s) to target a sprite, or set a default for the current
directory with 'fly sprites use'. On 'fly ssh console', 'fly proxy' and
'fly logs', -s means --select and opens a Machine picker.

Commands use your Fly.io login. Set SPRITE_TOKEN to use a Sprites API token instead.
`
	)

	cmd := command.New("sprites", short, long, nil)
	cmd.Aliases = []string{"sprite"}

	cmd.AddCommand(
		newCreate(),
		newList(),
		newInfo(),
		newStart(),
		newStop(),
		newSuspend(),
		newKeepAwake(),
		newUse(),
		newDestroy(),
		newConfig(),
		newURL(),
		newCheckpoint(),
		newRestore(),
		newFork(),
		newExec(),
		newConsole(),
		newAttach(),
		newSessions(),
		newLogs(),
		newServices(),
		newFile(),
		newProxy(),
		newNetworkPolicy(),
		newAutomations(),
		newGrants(),
		newConnectors(),
		newFlyNetwork(),
		newAPI(),
		newUsage(),
		newLabels(),
		newSpendLimit(),
		newSSHKeys(),
	)

	return cmd
}

// streaming tags a command whose output is a live stream, such as a terminal
// session, rather than a result that --json could describe.
func streaming(cmd *cobra.Command) *cobra.Command {
	command.TagStreamingCommand(cmd)

	return cmd
}
