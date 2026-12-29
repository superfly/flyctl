package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
)

func newList() *cobra.Command {
	const (
		short = "[experimental] List MCP servers"
		long  = `List the MCP servers configured in local MCP client config files, grouped by
file. Without a client flag (such as ` + "`--claude`" + `), the config files of all
known clients are read; missing files are skipped. For each server it shows
the details flyctl can read from its entry, such as the URL and app name.
Use ` + "`--json`" + ` for machine-readable output.
`
		usage = "list"
	)

	cmd := command.New(usage, short, long, runList)
	cmd.Args = cobra.ExactArgs(0)

	flag.Add(cmd,
		flag.App(),
		flag.StringArray{
			Name:        "config",
			Description: "Path to the MCP client configuration file (can be specified multiple times)",
		},
		flag.Bool{
			Name:        "json",
			Shorthand:   "j",
			Description: "Output in JSON format",
		},
	)

	for client, name := range McpClients {
		flag.Add(cmd,
			flag.Bool{
				Name:        client,
				Description: "List MCP servers from the " + name + " client configuration",
			},
		)
	}

	return cmd
}

func runList(ctx context.Context) error {
	// Check if the user has specified any client flags
	configSelected := false
	for client := range McpClients {
		configSelected = configSelected || flag.GetBool(ctx, client)
	}

	// if no cllent is selected, select all clients
	if !configSelected {
		for client := range McpClients {
			flag.SetString(ctx, client, "true")
		}
	}

	// Get a list of config paths
	configPaths, err := selectedConfigPaths(ctx, true, true)
	if err != nil {
		return err
	}

	// build a server map from all of the configs
	serverMap := make(map[string]any)

	for _, configPath := range configPaths {
		// if the configuration file doesn't exist, skip it
		if _, err := os.Stat(configPath.Path); err != nil {
			if os.IsNotExist(err) {
				continue
			}

			return err
		}

		// read the configuration file
		fileData, err := os.ReadFile(configPath.Path)
		if err != nil {
			return err
		}

		// parse the configuration file as JSON (tolerating comments and trailing commas)
		var data map[string]any
		if err := unmarshalJSONC(fileData, &data); err != nil {
			return fmt.Errorf("failed to parse %s: %w", configPath.Path, err)
		}

		if mcpServers, ok := data[configPath.ConfigName].(map[string]any); ok {
			// add metadata about the tool
			config := make(map[string]any)
			listedServers := make(map[string]any, len(mcpServers))
			config["mcpServers"] = listedServers
			config["configName"] = configPath.ConfigName

			if configPath.ToolName != "" {
				config["toolName"] = configPath.ToolName
			}

			serverMap[configPath.Path] = config

			// add metadata about each MCP server
			for name := range mcpServers {
				if _, ok := mcpServers[name].(map[string]any); ok {
					server, err := configExtract(configPath, name)
					if err != nil {
						return fmt.Errorf("failed to extract config for %s: %w", name, err)
					}

					listedServers[name] = redactListedServer(server)
				}
			}
		}
	}

	// if the user has specified the --json flag, output the server map as JSON
	if flag.GetBool(ctx, "json") {
		output, err := json.MarshalIndent(serverMap, "", "  ")
		if err != nil {
			return fmt.Errorf("failed to marshal server map: %w", err)
		}
		fmt.Println(string(output))

		return nil
	}

	// if no MCP servers were found, print a message and return
	if len(serverMap) == 0 {
		fmt.Println("No MCP servers found.")

		return nil
	}

	// print the server map in a human-readable format
	for pathName, configPath := range serverMap {
		fmt.Printf("Config Path: %s\n", pathName)
		if config, ok := configPath.(map[string]any); ok {
			if toolName, ok := config["toolName"].(string); ok {
				fmt.Printf("  Tool Name: %s\n", toolName)
			}

			if servers, ok := config["mcpServers"].(map[string]any); ok {
				for name := range servers {
					fmt.Printf("  MCP Server: %v\n", name)

					server, ok := servers[name].(map[string]any)

					if ok {
						for key, value := range server {
							if key != "command" && key != "args" {
								fmt.Printf("    %s: %v\n", key, value)
							}
						}
					}
				}
			}
		}
		fmt.Println()
	}

	return nil
}

func redactListedServer(server map[string]any) map[string]any {
	listed := make(map[string]any, 4)
	for _, key := range []string{"app", "transport", "type", "url"} {
		value, ok := server[key].(string)
		if !ok {
			continue
		}
		if key == "url" {
			value = redactListedURL(value)
		}
		listed[key] = value
	}

	return listed
}

func redactListedURL(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Opaque != "" || parsed.Host == "" {
		return "REDACTED"
	}

	if parsed.User != nil {
		parsed.User = url.User("REDACTED")
	}

	safeQuery := make(url.Values)
	for key, values := range parsed.Query() {
		if strings.EqualFold(key, "region") {
			safeQuery[key] = values
		}
	}
	parsed.RawQuery = safeQuery.Encode()
	parsed.Fragment = ""
	parsed.Path = ""
	parsed.RawPath = ""

	return parsed.String()
}
