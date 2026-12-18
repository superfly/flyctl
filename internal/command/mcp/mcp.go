package mcp

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/apex/log"
	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/command"
)

func New() *cobra.Command {
	const (
		short = `Run and connect Model Context Protocol (MCP) servers`

		long = `Experimental commands for Model Context Protocol (MCP) servers, which AI
clients such as Claude, Cursor and VS Code use to call tools.

Use ` + "`fly setup agent`" + ` to connect coding agents to the hosted Fly MCP server.
Run ` + "`fly mcp migrate`" + ` to move an existing local flyctl server to hosted MCP.
` + "`fly mcp add`" + `, ` + "`fly mcp remove`" + ` and ` + "`fly mcp list`" + ` manage entries in
local MCP client config files.
`
	)

	cmd := command.New("mcp", short, long, nil)
	cmd.AddCommand(
		NewProxy(),
		NewInspect(),
		removedServer(),
		newMigrate(),
		NewWrap(),

		NewAdd(),
		NewRemove(),

		NewLaunch(),
		NewDestroy(),

		newVolume(),
		newList(),
		newLogs(),
	)

	return cmd
}

// Recognize old client commands without parsing legacy flags or running
// the usual command preparers.
func removedServer() *cobra.Command {
	const migration = "fly mcp server has been removed. Run 'fly mcp migrate' to switch to hosted Fly MCP " +
		"or add https://mcp.fly.io manually with OAuth. " +
		"Verify hosted access before removing the local entry.\n" +
		"https://docs.fly.io/model-context-protocol/flyctl-server"

	return &cobra.Command{
		Use:                "server",
		Short:              "Migrate to the hosted Fly MCP server",
		Long:               migration,
		Hidden:             true,
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
				return cmd.Help()
			}

			return errors.New(migration)
		},
	}
}

// flyctl runs this executable with args. It's a variable so tests can replace it.
var flyctl = func(args ...string) error {
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("failed to find executable: %w", err)
	}

	log.Debugf("Running:", executable, strings.Join(args, " "))

	cmd := exec.Command(executable, args...)
	cmd.Env = os.Environ()
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin

	return cmd.Run()
}
