package mcp

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
)

func newLogs() *cobra.Command {
	const (
		short = "[experimental] Show logs for an MCP server"
		long  = `Show the logs of the Fly app behind an MCP server, by running ` + "`fly logs`" + `
for it. The server is an entry in an MCP client config, chosen with
` + "`--server`" + ` and one client flag (such as ` + "`--claude`" + `). Leave either out and
it is picked as described in ` + "`fly mcp remove --help`" + `. The app name is
worked out from the entry's URL. Logs stream until you stop the command,
unless you pass ` + "`--no-tail`" + `.
`
		usage = "logs"
	)

	cmd := command.New(usage, short, long, runLogs)
	cmd.Args = cobra.ExactArgs(0)

	flag.Add(cmd,
		flag.App(),
		flag.StringArray{
			Name:        "config",
			Description: "Path to the MCP client configuration file (can be specified multiple times)",
		},
		flag.String{
			Name:        "server",
			Description: "Name of the MCP server to show logs for",
		},
		flag.Bool{
			Name:        "json",
			Shorthand:   "j",
			Description: "Output in JSON format",
		},
		flag.Bool{
			Name:        "no-tail",
			Shorthand:   "n",
			Description: "Do not continually stream logs",
		},
	)

	for client, name := range McpClients {
		flag.Add(cmd,
			flag.Bool{
				Name:        client,
				Description: "Select MCP server from the " + name + " client configuration",
			},
		)
	}

	return cmd
}

func runLogs(ctx context.Context) error {
	name, configPaths, err := SelectServerAndConfig(ctx, false)
	if err != nil {
		return err
	}

	server, err := configExtract(configPaths[0], name)
	if err != nil {
		return err
	}

	if app, ok := server["app"].(string); ok {
		args := []string{"logs", "--app", app}

		if flag.GetBool(ctx, "json") {
			args = append(args, "--json")
		}

		if flag.GetBool(ctx, "no-tail") {
			args = append(args, "--no-tail")
		}

		if err := flyctl(args...); err != nil {
			return fmt.Errorf("failed to run 'fly logs': %w", err)
		}
	} else {
		return fmt.Errorf("MCP server %s does not have an app", name)
	}

	return nil
}
