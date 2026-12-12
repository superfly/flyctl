package mcp

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/apex/log"
	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/helpers"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/tailscale/hujson"
)

var McpClients = map[string]string{
	"claude":   "Claude",
	"vscode":   "VS Code",
	"cursor":   "Cursor",
	"neovim":   "Neovim",
	"windsurf": "Windsurf",
	"zed":      "Zed",
}

// ConfigPath represents a configuration file path
type ConfigPath struct {
	ToolName   string
	Path       string
	ConfigName string
}

func NewAdd() *cobra.Command {
	const (
		short = "[experimental] Add an app's MCP server to MCP client configs"
		long  = `Add an entry for an MCP server running on a Fly app to the config file of
each MCP client you name with a client flag (such as ` + "`--claude`" + ` or
` + "`--cursor`" + `) or ` + "`--config`" + `. The entry runs ` + "`fly mcp proxy`" + ` and is named
after the app unless you pass ` + "`--server`" + `. An existing entry with the same
name is replaced. The command fails unless you pass a client flag or
` + "`--config`" + `.

The server URL is the app's public URL, the app's .flycast address with
` + "`--flycast`" + `, or ` + "`--url`" + `. By default a random bearer token is
generated, stored in the app's FLY_MCP_BEARER_TOKEN secret and written into
the client entry. With ` + "`--user`" + `, FLY_MCP_USER and FLY_MCP_PASSWORD are
set instead, and you are prompted for the password if ` + "`--password`" + ` is
not given. Secrets are set with ` + "`fly secrets set`" + `, which restarts the
app's Machines if it has been deployed.
`
		usage = "add"
	)

	cmd := command.New(usage, short, long, runAdd, command.RequireAppName)
	cmd.Args = cobra.ExactArgs(0)

	flag.Add(cmd,
		flag.App(),
		flag.StringArray{
			Name:        "config",
			Description: "Path to the MCP client configuration file (can be specified multiple times)",
		},
		flag.String{
			Name:        "url",
			Description: "URL of the MCP wrapper server",
		},
		flag.String{
			Name:        "name",
			Description: "Name to use for the MCP server in the MCP client configuration",
			Hidden:      true,
		},
		flag.String{
			Name:        "server",
			Description: "Name to use for the MCP server in the MCP client configuration",
		},
		flag.String{
			Name:        "user",
			Description: "User to authenticate with",
		},
		flag.String{
			Name:        "password",
			Description: "Password to authenticate with",
		},
		flag.Bool{
			Name:        "bearer-token",
			Description: "Use bearer token for authentication",
			Default:     true,
		},
		flag.Bool{
			Name:        "flycast",
			Description: "Use wireguard and flycast for access",
		},
	)

	for client, name := range McpClients {
		flag.Add(cmd,
			flag.Bool{
				Name:        client,
				Description: "Add MCP server to the " + name + " client configuration",
			},
		)
	}

	return cmd
}

func NewRemove() *cobra.Command {
	const (
		short = "[experimental] Remove an MCP server from an MCP client config"
		long  = `Remove a named MCP server entry from one MCP client config file. Nothing is
changed on Fly.io; to also destroy the app, use ` + "`fly mcp destroy`" + `.

Say which file to change with one client flag (such as ` + "`--claude`" + `), and
name the entry with ` + "`--server`" + `. Without a client flag, even if you pass
` + "`--config`" + `, the config files of all known clients are considered, and you
choose one if more than one has servers. Without ` + "`--server`" + `, the server is
picked for you if there is only one, or you choose from a list; ` + "`--app`" + `
doesn't select it. Without a terminal, pass the client flag and ` + "`--server`" + `
when there is more than one choice.
`
		usage = "remove"
	)
	cmd := command.New(usage, short, long, runRemove, command.LoadAppNameIfPresent)
	cmd.Args = cobra.ExactArgs(0)

	flag.Add(cmd,
		flag.App(),
		flag.YesNoop(),
		flag.StringArray{
			Name:        "config",
			Description: "Path to the MCP client configuration file (can be specified multiple times)",
		},
		flag.String{
			Name:        "name",
			Description: "Name to use for the MCP server in the MCP client configuration",
			Hidden:      true,
		},
		flag.String{
			Name:        "server",
			Description: "Name to use for the MCP server in the MCP client configuration",
		},
	)

	for client, name := range McpClients {
		flag.Add(cmd,
			flag.Bool{
				Name:        client,
				Description: "Remove MCP server from the " + name + " client configuration",
			},
		)
	}

	return cmd
}

// selectConfigFile asks which configuration file to use. It's a variable so
// tests can answer it.
var selectConfigFile = func(ctx context.Context, choices []string) (int, error) {
	var index int
	err := prompt.Select(ctx, &index, "Select a configuration file", "", choices...)

	return index, err
}

func runAdd(ctx context.Context) error {
	// Check this first, so a command that can't write an entry doesn't replace
	// the app's secrets.
	configPaths, err := ListConfigPaths(ctx, true)
	if err != nil {
		return err
	} else if len(configPaths) == 0 {
		return errors.New("no configuration paths found")
	}

	appConfig := appconfig.ConfigFromContext(ctx)
	// An app named with --app wins over the one in fly.toml.
	if app := flag.GetApp(ctx); appConfig == nil || (app != "" && app != appConfig.AppName) {
		appName := appconfig.NameFromContext(ctx)
		if appName == "" {
			return errors.New("app name is required")
		} else {
			var err error
			appConfig, err = appconfig.FromRemoteApp(ctx, appName)
			if err != nil {
				return err
			}
		}
	}

	url := flag.GetString(ctx, "url")
	if url == "" {
		if flag.GetBool(ctx, "flycast") {
			url = "http://" + appConfig.AppName + ".flycast/"
		} else {
			appUrl := appConfig.URL()
			if appUrl == nil {
				return errors.New("The app doesn't expose a public http service")
			}
			url = appUrl.String()
		}
	}

	args := []string{"mcp", "proxy", "--url", url}

	user := flag.GetString(ctx, "user")
	if user != "" {
		args = append(args, "--user", user)

		password := flag.GetString(ctx, "password")
		if password == "" {
			switch err := prompt.Password(ctx, &password, "Password:", true); {
			case prompt.IsNonInteractive(err):
				// Don't protect the server with an empty password.
				return prompt.NonInteractiveError("--password must be specified with --user when not running interactively")
			case err != nil:
				return fmt.Errorf("failed to get password: %w", err)
			}
		}
		args = append(args, "--password", password)

		if err := flyctl("secrets", "set", "FLY_MCP_USER="+user, "FLY_MCP_PASSWORD="+password, "--app", appConfig.AppName); err != nil {
			return fmt.Errorf("failed to set user/password secrets': %w", err)
		}

	} else if flag.GetBool(ctx, "bearer-token") {
		// Generate a secure random 24 character base64 encoded string for bearerToken
		b := make([]byte, 18) // 18 bytes = 24 base64 characters
		_, err := rand.Read(b)
		if err != nil {
			return fmt.Errorf("failed to generate bearer token: %w", err)
		}
		bearerTokenStr := base64.StdEncoding.EncodeToString(b)
		args = append(args, "--bearer-token", bearerTokenStr)

		if err := flyctl("secrets", "set", "FLY_MCP_BEARER_TOKEN="+bearerTokenStr, "--app", appConfig.AppName); err != nil {
			return fmt.Errorf("failed to set bearer token secret': %w", err)
		}
	}

	server := flag.GetString(ctx, "server")
	if server == "" {
		server = flag.GetString(ctx, "name")
		if server == "" {
			server = appConfig.AppName
		}
	}

	flyctlExecutable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("failed to find executable: %w", err)
	}

	for _, configPath := range configPaths {
		err = UpdateConfig(ctx, configPath.Path, configPath.ConfigName, server, flyctlExecutable, args)
		if err != nil {
			return fmt.Errorf("failed to update configuration at %s: %w", configPath.Path, err)
		}
	}

	return nil
}

// Build a list of configuration paths to update
func ListConfigPaths(ctx context.Context, configIsArray bool) ([]ConfigPath, error) {
	log := logger.FromContext(ctx)

	var paths []ConfigPath

	// Get home directory
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("failed to get home directory: %w", err)
	}

	// OS-specific paths
	var configDir string
	switch runtime.GOOS {
	case "darwin":
		configDir = filepath.Join(home, "Library", "Application Support")
	case "windows":
		configDir = filepath.Join(home, "AppData", "Roaming")
	default:
		configDir = filepath.Join(home, ".config")
	}

	// Claude configuration
	if flag.GetBool(ctx, "claude") {
		claudePath := resolveClaudeConfigPath(home, configDir)
		log.Debugf("Adding Claude configuration path: %s", claudePath)
		paths = append(paths, ConfigPath{ToolName: "claude", Path: claudePath})
	}

	// VS Code configuration
	if flag.GetBool(ctx, "vscode") {
		vscodePath := filepath.Join(configDir, "Code", "User", "settings.json")
		log.Debugf("Adding VS Code configuration path: %s", vscodePath)
		paths = append(paths, ConfigPath{ToolName: "vscode", Path: vscodePath, ConfigName: "mcp"})
	}

	// Cursor configuration
	if flag.GetBool(ctx, "cursor") {
		cursorPath := filepath.Join(configDir, "Cursor", "config.json")
		log.Debugf("Adding Cursor configuration path: %s", cursorPath)
		paths = append(paths, ConfigPath{ToolName: "cursor", Path: cursorPath})
	}

	// Neovim configuration
	if flag.GetBool(ctx, "neovim") {
		neovimPath := filepath.Join(configDir, "nvim", "init.json")
		log.Debugf("Adding Neovim configuration path: %s", neovimPath)
		paths = append(paths, ConfigPath{ToolName: "neovim", Path: neovimPath})
	}

	// Windsurf configuration
	if flag.GetBool(ctx, "windsurf") {
		windsurfPath := filepath.Join(home, ".codeium", "windsurf", "config.json")
		log.Debugf("Adding Windsurf configuration path: %s", windsurfPath)
		paths = append(paths, ConfigPath{ToolName: "windsurf", Path: windsurfPath})
	}

	// Zed configuration
	if flag.GetBool(ctx, "zed") {
		zedPath := filepath.Join(home, ".config", "zed", "settings.json")
		log.Debugf("Adding Zed configuration path: %s", zedPath)
		paths = append(paths, ConfigPath{ToolName: "zed", Path: zedPath, ConfigName: "context_servers"})
	}

	if configIsArray {
		// Add custom configuration paths
		for _, path := range flag.GetStringArray(ctx, "config") {
			path, err := filepath.Abs(path)
			if err != nil {
				return nil, fmt.Errorf("failed to get absolute path for %s: %w", path, err)
			}
			log.Debugf("Adding custom configuration path: %s", path)
			paths = append(paths, ConfigPath{Path: path})
		}
	} else {
		path := flag.GetString(ctx, "config")
		if path != "" {
			path, err := filepath.Abs(path)
			if err != nil {
				return nil, fmt.Errorf("failed to get absolute path for %s: %w", path, err)
			}
			log.Debugf("Adding custom configuration path: %s", path)
			paths = append(paths, ConfigPath{Path: path})
		}
	}

	for i, configPath := range paths {
		if configPath.ConfigName == "" {
			paths[i].ConfigName = "mcpServers"
		}
	}

	return paths, nil
}

func resolveClaudeConfigPath(home, configDir string) string {
	claudePath := filepath.Join(configDir, "Claude", "claude_desktop_config.json")
	if runtime.GOOS == "windows" {
		// On Windows, Claude Desktop can be installed via MSIX / Microsoft Store package,
		// where its configuration is located under AppData\Local\Packages\Claude_*\LocalCache\Roaming\Claude.
		var baseDirs []string
		if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
			baseDirs = append(baseDirs, localAppData)
		}
		fallbackLocal := filepath.Join(home, "AppData", "Local")
		if len(baseDirs) == 0 || !strings.EqualFold(baseDirs[0], fallbackLocal) {
			baseDirs = append(baseDirs, fallbackLocal)
		}

		for _, baseDir := range baseDirs {
			msixPattern := filepath.Join(baseDir, "Packages", "Claude_*", "LocalCache", "Roaming", "Claude", "claude_desktop_config.json")
			if matches, err := filepath.Glob(msixPattern); err == nil && len(matches) > 0 {
				return matches[0]
			}
			pkgPattern := filepath.Join(baseDir, "Packages", "Claude_*", "LocalCache", "Roaming", "Claude")
			if pkgMatches, err := filepath.Glob(pkgPattern); err == nil && len(pkgMatches) > 0 {
				return filepath.Join(pkgMatches[0], "claude_desktop_config.json")
			}
		}
	}
	return claudePath
}

func ServerMap(configPaths []ConfigPath) (map[string]any, error) {
	// build a server map from all of the configs
	serverMap := make(map[string]any)

	for _, configPath := range configPaths {
		// if the configuration file doesn't exist, skip it
		if _, err := os.Stat(configPath.Path); err != nil {
			if os.IsNotExist(err) {
				continue
			}

			return nil, err
		}

		// read the configuration file
		fileData, err := os.ReadFile(configPath.Path)
		if err != nil {
			return nil, err
		}

		// parse the configuration file as JSON (tolerating comments and trailing commas)
		var data map[string]any
		if err := unmarshalJSONC(fileData, &data); err != nil {
			return nil, fmt.Errorf("failed to parse %s: %w", configPath.Path, err)
		}

		if mcpServers, ok := data[configPath.ConfigName].(map[string]any); ok {
			// add metadata about the tool
			config := make(map[string]any)
			config["mcpServers"] = mcpServers
			config["configName"] = configPath.ConfigName

			if configPath.ToolName != "" {
				config["toolName"] = configPath.ToolName
			}

			serverMap[configPath.Path] = config

			// add metadata about each MCP server
			for name := range mcpServers {
				if serverMap, ok := mcpServers[name].(map[string]any); ok {
					server, err := configExtract(configPath, name)
					if err != nil {
						return nil, fmt.Errorf("failed to extract config for %s: %w", name, err)
					}

					for key, value := range server {
						if key != "command" && key != "args" {
							serverMap[key] = value
						}
					}

					mcpServers[name] = serverMap
				}
			}
		}
	}

	return serverMap, nil
}

func SelectServerAndConfig(ctx context.Context, configIsArray bool) (string, []ConfigPath, error) {
	server := flag.GetString(ctx, "server")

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
	configPaths, err := ListConfigPaths(ctx, true)
	if err != nil {
		return "", nil, err
	}

	var serverMap map[string]any

	if len(configPaths) > 1 || server == "" {
		serverMap, err = ServerMap(configPaths)
		if err != nil {
			return "", nil, fmt.Errorf("failed to get server map: %w", err)
		}
	}

	if len(configPaths) == 0 {
		return "", nil, errors.New("no configuration paths found")
	} else if len(configPaths) > 1 && !configIsArray {
		choices := make([]string, 0)
		choicePaths := make([]ConfigPath, 0)
		for _, configPath := range configPaths {
			if config, ok := serverMap[configPath.Path].(map[string]any); ok {
				if servers, ok := config["mcpServers"].(map[string]any); ok && len(servers) > 0 {
					if toolName, ok := config["toolName"].(string); ok {
						choices = append(choices, toolName)
					} else {
						choices = append(choices, configPath.Path)
					}
					choicePaths = append(choicePaths, configPath)
				}
			}
		}

		index := 0
		if len(choices) == 0 {
			return "", nil, errors.New("no MCP servers found in the selected configuration files")
		} else if len(choices) > 1 {
			switch index, err = selectConfigFile(ctx, choices); {
			case err == nil:
			case prompt.IsNonInteractive(err):
				return "", nil, mcpChoiceRequired(ctx, "claude", "an MCP client must be specified when not running interactively", "pass one client flag, such as --claude or --cursor")
			default:
				return "", nil, fmt.Errorf("failed to select configuration file: %w", err)
			}

		}

		// Only offer the servers of the chosen configuration file.
		selected := choicePaths[index]
		configPaths = []ConfigPath{selected}
		serverMap = map[string]any{selected.Path: serverMap[selected.Path]}
	}

	if server == "" {
		if len(serverMap) == 0 {
			return "", configPaths, errors.New("no MCP servers found in the selected configuration files")
		}
		// Select a server from the server map
		var index int
		choices := make([]string, 0)
		for _, configPath := range serverMap {
			if config, ok := configPath.(map[string]any); ok {
				if servers, ok := config["mcpServers"].(map[string]any); ok {
					for name := range servers {
						choices = append(choices, name)
					}
				}
			}
		}

		if len(choices) == 0 {
			return "", configPaths, errors.New("no MCP servers found in the selected configuration files")
		} else if len(choices) == 1 {
			server = choices[0]
			log.Debugf("Only one MCP server found: %s", server)
		} else {
			switch err = prompt.Select(ctx, &index, "Select a MCP server", "", choices...); {
			case err == nil:
				server = choices[index]
				log.Debugf("Selected MCP server: %s", server)
			case prompt.IsNonInteractive(err):
				return "", nil, mcpChoiceRequired(ctx, "server", "an MCP server must be specified when not running interactively", "pass --server <name>")
			default:
				return "", configPaths, fmt.Errorf("failed to select MCP server: %w", err)
			}
		}
	}

	return server, configPaths, nil
}

// UpdateConfig updates the configuration at the specified path with the MCP servers
func UpdateConfig(ctx context.Context, path string, configKey string, server string, command string, args []string) error {
	return updateConfig(ctx, path, configKey, server, command, args, true)
}

func updateConfig(ctx context.Context, path string, configKey string, server string, command string, args []string, replace bool) error {
	log.Debugf("Updating configuration at %s", path)

	if configKey == "" {
		configKey = "mcpServers"
	}

	// Create directory if it doesn't exist
	dir := filepath.Dir(path)
	err := os.MkdirAll(dir, 0755)
	if err != nil {
		return fmt.Errorf("failed to create directory %s: %w", dir, err)
	}

	// Initialize configuration data map
	configData := make(map[string]any)

	// Read existing configuration if it exists
	fileExists := false
	fileData, err := os.ReadFile(path)
	if err == nil {
		fileExists = true
		// File exists, parse it (tolerating comments and trailing commas)
		err = unmarshalJSONC(fileData, &configData)
		if err != nil {
			return fmt.Errorf("failed to parse existing configuration at %s: %w", path, err)
		} else {
			log.Debugf("Successfully read existing configuration at %s", path)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		log.Debugf("Configuration file doesn't exist, will create a new one")
	} else {
		return fmt.Errorf("failed to read existing configuration at %s: %w", path, err)
	}

	// Get or create mcpServers field in config
	var mcpServers map[string]any

	if mcpServersRaw, exists := configData[configKey]; exists {
		if mcpMap, ok := mcpServersRaw.(map[string]any); ok {
			mcpServers = mcpMap
			log.Debugf("Found existing %s with %d entries", configKey, len(mcpServers))
		} else {
			return fmt.Errorf("%s field exists in %s but is not a map", configKey, path)
		}
	} else {
		log.Debugf("No %s field found, creating a new one", configKey)
		mcpServers = make(map[string]any)
	}

	// Merge the new MCP server with existing ones
	if _, exists := mcpServers[server]; exists {
		if !replace {
			log.Debugf("Keeping existing MCP server: %s", server)

			return nil
		}
		log.Debugf("Replacing existing MCP server: %s", server)
	} else {
		log.Debugf("Adding new MCP server: %s", server)
	}

	// Build the server map
	serverMap := map[string]any{
		"command": command,
		"args":    args,
	}

	// Update the server in the existing map
	mcpServers[server] = serverMap

	// Update the mcpServers field in the config
	configData[configKey] = mcpServers

	// Write the updated configuration
	updatedData, err := json.MarshalIndent(configData, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal updated configuration: %w", err)
	}

	if err := writeConfigFile(path, updatedData); err != nil {
		return fmt.Errorf("Failed to write updated configuration to %s: %v", path, err)
	}

	if fileExists {
		log.Debugf("Successfully updated existing configuration at %s", path)
	} else {
		log.Debugf("Successfully created new configuration at %s", path)
	}

	return nil
}

func runRemove(ctx context.Context) error {
	var err error

	server, configPaths, err := SelectServerAndConfig(ctx, false)
	if err != nil {
		return err
	}

	for _, configPath := range configPaths {
		err = removeConfig(ctx, configPath.Path, configPath.ConfigName, server)
		if err != nil {
			return fmt.Errorf("failed to update configuration at %s: %w", configPath.Path, err)
		}
	}

	return nil
}

// writeConfigFile writes an MCP client configuration readable only by its
// owner, since the configuration can carry a Fly API token.
func writeConfigFile(path string, data []byte) error {
	return helpers.WriteFileAtomically(path, data, 0o600)
}

// removeConfig removes the MCP server from the configuration at the specified path
func removeConfig(ctx context.Context, path string, configKey string, name string) error {
	log := logger.FromContext(ctx)

	log.Debugf("Removing from configuration at %s", path)

	// Read existing configuration if it exists
	fileData, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("failed to read configuration at %s: %w", path, err)
	}

	// Parse the existing configuration (tolerating comments and trailing commas)
	configData := make(map[string]any)
	err = unmarshalJSONC(fileData, &configData)
	if err != nil {
		return fmt.Errorf("failed to parse existing configuration at %s: %w", path, err)
	} else {
		log.Debugf("Successfully read existing configuration at %s", path)
	}

	// Get the mcpServers field in config
	var mcpServers map[string]any
	if mcpServersRaw, exists := configData[configKey]; exists {
		if mcpMap, ok := mcpServersRaw.(map[string]any); ok {
			mcpServers = mcpMap
			log.Debugf("Found existing %s with %d entries", configKey, len(mcpServers))
		} else {
			return fmt.Errorf("%s field exists in %s but is not a map", configKey, path)
		}
	} else {
		log.Warnf("No %s field found, nothing to remove", configKey)

		return nil
	}

	// Remove the MCP server from the existing map
	if _, exists := mcpServers[name]; exists {
		log.Debugf("Removing existing MCP server: %s", name)
		delete(mcpServers, name)
	} else {
		log.Warnf("MCP server %s not found, nothing to remove", name)

		return nil
	}

	// Update the mcpServers field in the config
	configData[configKey] = mcpServers

	// Write the updated configuration
	updatedData, err := json.MarshalIndent(configData, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal updated configuration: %w", err)
	}

	if err := writeConfigFile(path, updatedData); err != nil {
		return fmt.Errorf("Failed to write updated configuration to %s: %v", path, err)
	}

	log.Debugf("Successfully updated existing configuration at %s", path)

	return nil
}

// Server represents a server configuration in the JSON file
type MCPServer struct {
	Args    []string `json:"args"`
	Command string   `json:"command"`
}

func configExtract(config ConfigPath, server string) (map[string]any, error) {
	// Check if the file exists
	// Read the configuration file
	data, err := os.ReadFile(config.Path)
	if err != nil {
		return nil, fmt.Errorf("Error reading file: %v", err)
	}

	// Parse the JSON data (tolerating comments and trailing commas)
	jsonConfig := make(map[string]any)
	if err := unmarshalJSONC(data, &jsonConfig); err != nil {
		return nil, fmt.Errorf("Error parsing JSON: %v", err)
	}

	jsonServers, ok := jsonConfig[config.ConfigName].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("Error finding MCP server configuration: %v", err)
	}

	serverConfig, ok := jsonServers[server].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("Error finding MCP server configuration: %v", err)
	}

	args, ok := serverConfig["args"].([]any)

	if ok {
		for i, arg := range args {
			if arg == "--bearer-token" && i+1 < len(args) {
				serverConfig["bearer-token"] = args[i+1]
			}

			if arg == "--url" && i+1 < len(args) {
				appUrl := args[i+1]
				serverConfig["url"] = appUrl

				if appUrlStr, ok := appUrl.(string); ok {
					parsedURL, err := url.Parse(appUrlStr)
					if err == nil {
						hostnameParts := strings.Split(parsedURL.Hostname(), ".")
						if len(hostnameParts) > 2 && hostnameParts[len(hostnameParts)-1] == "dev" && hostnameParts[len(hostnameParts)-2] == "fly" {
							serverConfig["app"] = hostnameParts[len(hostnameParts)-3]
						} else if len(hostnameParts) > 1 && hostnameParts[len(hostnameParts)-1] == "flycast" {
							serverConfig["app"] = hostnameParts[len(hostnameParts)-2]
						} else if len(hostnameParts) > 1 && hostnameParts[len(hostnameParts)-1] == "internal" {
							serverConfig["app"] = hostnameParts[len(hostnameParts)-2]
						}
					}
				}
			}
		}
	}

	return serverConfig, nil
}

// unmarshalJSONC unmarshals JSONC (JSON with line/block comments and trailing
// commas) into v. Editor settings files — Zed, VS Code, Cursor, Neovim,
// Windsurf — commonly use JSONC, and flyctl needs to tolerate that on the
// read side. Writes still emit strict JSON; see #4430 for context.
func unmarshalJSONC(data []byte, v any) error {
	standardized, err := hujson.Standardize(data)
	if err != nil {
		return err
	}

	return json.Unmarshal(standardized, v)
}

// mcpChoiceRequired is the error for a selection that can't be prompted for.
// It adds the hint only when the running command registers flagName.
//
// The client hint leaves out --config: when no client flag is set every client
// is selected, so a --config path adds one more choice instead of making one.
func mcpChoiceRequired(ctx context.Context, flagName, msg, hint string) error {
	if prompt.HasFlag(ctx, flagName) {
		msg += ": " + hint
	}

	return prompt.NonInteractiveError(msg)
}
