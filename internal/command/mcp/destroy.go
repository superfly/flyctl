package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/apex/log"
	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
)

func NewDestroy() *cobra.Command {
	const (
		short = "[experimental] Destroy an MCP stdio server"
		long  = `Destroy the Fly app that runs an MCP server, with ` + "`fly apps destroy`" + `. This
permanently deletes the app, its Machines, and its volumes with all the
data on them. You are asked to confirm unless you pass ` + "`--yes`" + `.

The app is taken from ` + "`--app`" + `, ` + "`FLY_APP`" + ` or fly.toml. Otherwise it is
worked out from the server's URL in an MCP client config: pass ` + "`--server`" + `
and one client flag (such as ` + "`--claude`" + `) to say which entry.

If you pass a client flag or ` + "`--config`" + `, or the app was worked out from a
client config, ` + "`fly mcp remove`" + ` then removes the entry from the file the app
was worked out from. If a server of the same name in several files points at
different apps, destroy refuses to run: narrow it with one client flag (such
as ` + "`--claude`" + `) or ` + "`--config`" + `.
`
		usage = "destroy"
	)

	cmd := command.New(usage, short, long, runDestroy, command.LoadAppNameIfPresent)
	cmd.Args = cobra.ExactArgs(0)

	flag.Add(cmd,
		flag.App(),

		flag.String{
			Name:        "server",
			Description: "Name of the MCP server in the MCP client configuration",
		},
		flag.StringArray{
			Name:        "config",
			Description: "Path to the MCP client configuration file",
		},
		flag.Bool{
			Name:        "yes",
			Description: "Accept all confirmations",
			Shorthand:   "y",
		},
	)

	for client, name := range McpClients {
		flag.Add(cmd,
			flag.Bool{
				Name:        client,
				Description: "Remove MCP server from to the " + name + " client configuration",
			},
		)
	}

	return cmd
}

// destroyTarget is the app runDestroy destroys, plus where its MCP server
// entry lives when the app was worked out from a client config.
type destroyTarget struct {
	appName    string
	server     string
	configPath ConfigPath
	fromConfig bool
}

// resolveDestroyTarget resolves the app to destroy before anything is
// destroyed. When the app is not named by --app, FLY_APP or fly.toml, it is
// worked out from the named server's entry in the client configs. Every
// config file is checked for that server: if files disagree about which app
// it points at, resolving fails instead of guessing configPaths[0]. The
// single file the app came from is kept, so the entry can be removed from
// exactly that file afterwards.
func resolveDestroyTarget(ctx context.Context) (destroyTarget, error) {
	if appName := appconfig.NameFromContext(ctx); appName != "" {
		return destroyTarget{appName: appName}, nil
	}

	// configIsArray=true: don't let SelectServerAndConfig pick a file for us.
	// Picking is exactly how the wrong app got destroyed, and it would hide
	// a disagreement between files.
	server, configPaths, err := SelectServerAndConfig(ctx, true)
	if err != nil {
		return destroyTarget{}, err
	}

	if len(configPaths) == 0 {
		return destroyTarget{}, fmt.Errorf("No app name or MCP client configuration file provided")
	}

	type resolvedEntry struct {
		path ConfigPath
		app  string
	}

	var containing []resolvedEntry
	for _, configPath := range configPaths {
		contains, err := configContainsServer(configPath, server)
		if err != nil {
			return destroyTarget{}, err
		}
		if !contains {
			continue
		}

		mcpConfig, err := configExtract(configPath, server)
		if err != nil {
			return destroyTarget{}, err
		}

		app, _ := mcpConfig["app"].(string)
		containing = append(containing, resolvedEntry{path: configPath, app: app})
	}

	if len(containing) == 0 {
		return destroyTarget{}, fmt.Errorf("MCP server %q not found in any of the selected configuration files", server)
	}

	if len(containing) == 1 {
		if containing[0].app == "" {
			return destroyTarget{}, fmt.Errorf("No app name found in MCP client configuration")
		}

		return destroyTarget{appName: containing[0].app, server: server, configPath: containing[0].path, fromConfig: true}, nil
	}

	distinct := map[string]bool{}
	unknown := false
	for _, entry := range containing {
		if entry.app == "" {
			unknown = true
		} else {
			distinct[entry.app] = true
		}
	}

	if len(distinct) == 1 && !unknown {
		// The same app in several files: unambiguous which app to destroy.
		// The first containing file (in ListConfigPaths order) is the one
		// the entry is removed from afterwards.
		first := containing[0]

		return destroyTarget{appName: first.app, server: server, configPath: first.path, fromConfig: true}, nil
	}

	var b strings.Builder
	fmt.Fprintf(&b, "MCP server %q found in multiple configuration files pointing at different apps, refusing to destroy any of them:", server)
	for _, entry := range containing {
		app := entry.app
		if app == "" {
			app = "unknown app"
		}
		fmt.Fprintf(&b, "\n  %s: %s", entry.path.Path, app)
	}
	fmt.Fprintf(&b, "\nPass one client flag (such as --claude) or --config to say which entry to destroy, or pass --app.")

	return destroyTarget{}, errors.New(b.String())
}

// configContainsServer reports whether the config at configPath has an entry
// for server. A missing file simply has no entries.
func configContainsServer(configPath ConfigPath, server string) (bool, error) {
	data, err := os.ReadFile(configPath.Path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}

		return false, fmt.Errorf("failed to read %s: %w", configPath.Path, err)
	}

	var jsonConfig map[string]any
	if err := unmarshalJSONC(data, &jsonConfig); err != nil {
		return false, fmt.Errorf("failed to parse %s: %w", configPath.Path, err)
	}

	servers, ok := jsonConfig[configPath.ConfigName].(map[string]any)
	if !ok {
		return false, nil
	}

	_, ok = servers[server]

	return ok, nil
}

func runDestroy(ctx context.Context) error {
	target, err := resolveDestroyTarget(ctx)
	if err != nil {
		return err
	}
	appName := target.appName

	flapsClient := flapsutil.ClientFromContext(ctx)
	_, err = flapsClient.GetApp(ctx, appName)
	if err != nil {
		return fmt.Errorf("app not found: %w", err)
	}

	// Destroy the app
	args := []string{"apps", "destroy", appName}

	if flag.GetBool(ctx, "yes") {
		args = append(args, "--yes")
	}

	if err := flyctl(args...); err != nil {
		return fmt.Errorf("failed to destroy app': %w", err)
	}

	_, err = flapsClient.GetApp(ctx, appName)
	if err == nil {
		return fmt.Errorf("app not destroyed: %s", appName)
	}

	if target.fromConfig {
		// Remove the entry in-process from the one file the app was worked
		// out from. Shelling out to `fly mcp remove --config <path>` would
		// be wrong: runRemove -> SelectServerAndConfig treats a run with
		// no client flag as "all clients" (even with --config), so with
		// >=2 server-bearing configs it re-prompts, and fails outright
		// non-interactively -- after the app is already gone. removeConfig
		// targets exactly this file/key, so no selection, prompt or
		// subprocess. ConfigPath.ConfigName is always set here:
		// ListConfigPaths defaults it to mcpServers (zed's is
		// context_servers, vscode's is mcp).
		if err := removeConfig(ctx, target.configPath.Path, target.configPath.ConfigName, target.server); err != nil {
			return fmt.Errorf("failed to remove MCP server %q from %s: %w", target.server, target.configPath.Path, err)
		}

		return nil
	}

	args = []string{}

	// The app came from --app, FLY_APP or fly.toml, so the client flags
	// on the context are only the ones the user passed.
	for client := range McpClients {
		if flag.GetBool(ctx, client) {
			args = append(args, "--"+client)
		}
	}

	for _, config := range flag.GetStringArray(ctx, "config") {
		if config != "" {
			log.Debugf("Removing %s from the MCP client configuration", config)
			args = append(args, "--config", config)
		}
	}

	if len(args) > 0 {
		args = append([]string{"mcp", "remove"}, args...)

		if server := flag.GetString(ctx, "server"); server != "" && !slices.Contains(args, "--server") {
			args = append(args, "--server", server)
		}

		// Run 'fly mcp remove ...'
		if err := flyctl(args...); err != nil {
			return fmt.Errorf("failed to run 'fly mcp remove': %w", err)
		}

		log.Debug(strings.Join(args, " "))
	}

	return nil
}
