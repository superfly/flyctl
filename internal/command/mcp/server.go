package mcp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"

	mcpGo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/command"
	mcpServer "github.com/superfly/flyctl/internal/command/mcp/server"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagnames"
)

var COMMANDS = slices.Concat(
	mcpServer.AppCommands,
	mcpServer.CertsCommands,
	mcpServer.IPCommands,
	mcpServer.LogCommands,
	mcpServer.MachineCommands,
	mcpServer.OrgCommands,
	mcpServer.PagesCommands,
	mcpServer.PlatformCommands,
	mcpServer.SecretsCommands,
	mcpServer.StatusCommands,
	mcpServer.VolumeCommands,
)

type contextKey string

const authTokenKey contextKey = "authToken"

type serverPolicy uint8

const (
	serverPolicyLegacy serverPolicy = iota
	serverPolicyReadOnly
	serverPolicyAllowWrite
)

func selectedServerPolicy(ctx context.Context) (serverPolicy, error) {
	readOnly := flag.GetBool(ctx, "read-only")
	allowWrite := flag.GetBool(ctx, "allow-write")
	if readOnly && allowWrite {
		return serverPolicyLegacy, fmt.Errorf("--read-only and --allow-write cannot be used together")
	}
	if readOnly {
		return serverPolicyReadOnly, nil
	}
	if allowWrite {
		return serverPolicyAllowWrite, nil
	}

	return serverPolicyLegacy, nil
}

func serverPolicyArgs(policy serverPolicy) []string {
	switch policy {
	case serverPolicyLegacy:
		return nil
	case serverPolicyReadOnly:
		return []string{"--read-only"}
	case serverPolicyAllowWrite:
		return []string{"--allow-write"}
	default:
		panic("invalid MCP server policy")
	}
}

func commandsForPolicy(policy serverPolicy) ([]mcpServer.FlyCommand, error) {
	switch policy {
	case serverPolicyLegacy, serverPolicyReadOnly, serverPolicyAllowWrite:
	default:
		return nil, fmt.Errorf("invalid MCP server policy")
	}

	commands := make([]mcpServer.FlyCommand, 0, len(COMMANDS))
	seen := make(map[string]struct{}, len(COMMANDS))
	for _, cmd := range COMMANDS {
		if cmd.ToolName == "" {
			return nil, fmt.Errorf("MCP tool has no name")
		}
		if _, ok := seen[cmd.ToolName]; ok {
			return nil, fmt.Errorf("duplicate MCP tool name %q", cmd.ToolName)
		}
		seen[cmd.ToolName] = struct{}{}

		switch cmd.Access {
		case mcpServer.ToolAccessReadOnly:
			commands = append(commands, cmd)
		case mcpServer.ToolAccessMutating:
			if policy != serverPolicyReadOnly {
				commands = append(commands, cmd)
			}
		default:
			return nil, fmt.Errorf("MCP tool %q has no access policy", cmd.ToolName)
		}
	}

	return commands, nil
}

func toolAccessOptions(access mcpServer.ToolAccess) []mcpGo.ToolOption {
	if access == mcpServer.ToolAccessReadOnly {
		return []mcpGo.ToolOption{
			mcpGo.WithReadOnlyHintAnnotation(true),
			mcpGo.WithDestructiveHintAnnotation(false),
		}
	}

	return []mcpGo.ToolOption{mcpGo.WithReadOnlyHintAnnotation(false)}
}

func newServer() *cobra.Command {
	const (
		short = "[experimental] Start a flyctl MCP server"
		long  = `Run flyctl as a local MCP server whose tools run fly commands with your
access token: apps, machines, volumes, secrets, certificates, IPs, logs,
organizations and status. Those tools include destructive ones, such as
destroying apps, Machines and volumes. By default it serves MCP over stdio.
Use ` + "`--read-only`" + ` to expose only tools that cannot change Fly state, or
` + "`--allow-write`" + ` to explicitly expose the complete tool set. For compatibility,
omitting both flags still exposes the complete set for now and prints a
deprecation warning.

The unauthenticated HTTP transport is deprecated and will be removed. Existing
users can still select it with ` + "`--stream`" + ` or ` + "`--sse`" + `, which serves on
127.0.0.1 port 8080 by default (see ` + "`--port`" + ` and ` + "`--bind-addr`" + `). A request
without its own token runs with yours, so anyone who can reach the port can
run these tools as you. Don't bind it to an address other machines can reach.
Access-policy flags apply to the server process; they cannot be stored in a
separate HTTP proxy client entry.

With a client flag (such as ` + "`--claude`" + `) or ` + "`--config`" + `, the server doesn't
start: instead an entry named "flyctl" (or ` + "`--server`" + `) is written to that
client's config, which runs ` + "`fly mcp server --read-only`" + ` by default. An existing
stdio entry with that name is kept unless you pass ` + "`--read-only`" + ` or ` + "`--allow-write`" + `
to replace it explicitly. With ` + "`--stream`" + ` or ` + "`--sse`" + `, the named entry is
replaced with a connection to 127.0.0.1 at ` + "`--port`" + `; start that
server separately, by running this command with the same transport and port
and no client flag. The server uses the Fly access token supplied when it
starts. Use the same access-policy flag when starting a separately configured
HTTP server. ` + "`--inspector`" + ` opens the MCP Inspector through ` + "`npx`" + ` with
read-only tools by default; pass ` + "`--allow-write`" + ` to include mutating tools.

This is distinct from the hosted Fly MCP server that ` + "`fly setup agent`" + `
configures.
`
		usage = "server"
	)

	cmd := command.New(usage, short, long, runServer)
	cmd.Args = cobra.ExactArgs(0)
	cmd.Hidden = true

	flag.Add(cmd,
		flag.Bool{
			Name:        "read-only",
			Description: "Expose only tools that do not change Fly state",
		},
		flag.Bool{
			Name:        "allow-write",
			Description: "Explicitly expose tools that can change Fly state",
		},
		flag.Bool{
			Name:        "inspector",
			Description: "Launch MCP inspector: a developer tool for testing and debugging MCP servers",
			Default:     false,
			Shorthand:   "i",
		},
		flag.String{
			Name:        "server",
			Description: "Name to use for the MCP server in the MCP client configuration",
		},
		flag.StringArray{
			Name:        "config",
			Description: "Path to the MCP client configuration file (can be specified multiple times)",
		},
		flag.Bool{
			Name:        "stream",
			Description: "Enable HTTP streaming output for MCP commands",
		},
		flag.Bool{
			Name:        "sse",
			Description: "Enable Server-Sent Events (SSE) for MCP commands",
		},
		flag.Int{
			Name:        "port",
			Description: "Port to run the MCP server on (default is 8080)",
			Default:     8080,
		},
		flag.String{
			Name:        flagnames.BindAddr,
			Shorthand:   "b",
			Default:     "127.0.0.1",
			Description: "Local address to bind to",
		},
	)

	for client, name := range McpClients {
		flag.Add(cmd,
			flag.Bool{
				Name:        client,
				Description: "Add flyctl MCP server to the " + name + " client configuration",
			},
		)
	}

	for _, name := range []string{"stream", "sse", "port", flagnames.BindAddr} {
		_ = cmd.Flags().MarkDeprecated(name, "the unauthenticated fly mcp server HTTP transport will be removed; use stdio or the hosted Fly MCP server")
	}

	return cmd
}

func runServer(ctx context.Context) error {
	policy, err := selectedServerPolicy(ctx)
	if err != nil {
		return err
	}

	flyctl, err := os.Executable()
	if err != nil {
		return fmt.Errorf("failed to find executable: %w", err)
	}

	configs, err := ListConfigPaths(ctx, true)
	if err != nil {
		return fmt.Errorf("failed to list MCP client configuration paths: %w", err)
	}

	stream := flag.GetBool(ctx, "stream")
	sse := flag.GetBool(ctx, "sse")
	if len(configs) > 0 && (stream || sse) && policy != serverPolicyLegacy {
		return fmt.Errorf("access policy flags configure the server and cannot be stored in an HTTP proxy config; write the config without a policy flag, then start the server separately with %s", serverPolicyArgs(policy)[0])
	}

	if flag.GetBool(ctx, "inspector") || len(configs) > 0 {
		server := flag.GetString(ctx, "server")
		if server == "" {
			server = "flyctl"
		}

		args := append([]string{"mcp", "server"}, serverPolicyArgs(policy)...)

		if stream || sse {
			args = localProxyArgs(flag.GetInt(ctx, "port"), stream)
		}

		if len(configs) > 0 {
			configArgs := args
			replace := true
			if !stream && !sse && policy == serverPolicyLegacy {
				configArgs = []string{"mcp", "server", "--read-only"}
				replace = false
			}
			for _, config := range configs {
				if err := updateConfig(ctx, config.Path, config.ConfigName, server, flyctl, configArgs, nil, replace); err != nil {
					return fmt.Errorf("failed to update MCP client config %s: %w", config.Path, err)
				}
			}
		}

		if flag.GetBool(ctx, "inspector") {
			inspectorArgs := inspectorServerArgs(policy, flag.GetInt(ctx, "port"), stream, sse)

			// If sse or stream, start flyctl mcp server in the background
			if stream || sse {
				cmd, cleanup, err := commandWithAccessToken(flyctl, inspectorArgs, handoffAccessToken(ctx))
				if err != nil {
					return fmt.Errorf("failed to prepare flyctl mcp server credentials: %w", err)
				}
				cmd.Stdout = os.Stdout
				cmd.Stderr = os.Stderr
				if err := cmd.Start(); err != nil {
					cleanup()
					return fmt.Errorf("failed to start flyctl mcp server in background: %w", err)
				}
				defer func() {
					if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
						fmt.Fprintf(os.Stderr, "failed to kill background flyctl mcp server: %v\n", err)
					}
					_, _ = cmd.Process.Wait()
					cleanup()
				}()
			} else {
				args = inspectorArgs
			}

			// Launch MCP inspector
			args = append([]string{"@modelcontextprotocol/inspector@latest", flyctl}, args...)
			cmd := exec.Command("npx", args...)
			cmd.Env = os.Environ()
			cmd.Stdin = os.Stdin
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			if err := cmd.Run(); err != nil {
				return fmt.Errorf("failed to launch MCP inspector: %w", err)
			}

		}

		return nil
	}

	commands, err := commandsForPolicy(policy)
	if err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, localServerMigrationWarning(policy))

	// Create MCP server
	srv := server.NewMCPServer(
		"FlyMCP 🚀",
		buildinfo.Info().Version.String(),
	)
	serverToken := handoffAccessToken(ctx)

	// Register commands
	for _, cmd := range commands {
		// Create a tool function for each command
		tool := func(ctx context.Context, request mcpGo.CallToolRequest) (*mcpGo.CallToolResult, error) {
			// Extract arguments from the request
			args := make(map[string]string)
			argMap, ok := request.Params.Arguments.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("invalid arguments: expected map[string]any")
			}
			for argName, argValue := range argMap {
				description, ok := cmd.ToolArgs[argName]
				if !ok {
					return nil, fmt.Errorf("unknown argument %s", argName)
				}

				// Accept and drop deprecated arguments, so calls written
				// before an argument was removed keep working.
				if description.Deprecated {
					continue
				}

				if description.Required && argValue == nil {
					return nil, fmt.Errorf("argument %s is required", argName)
				}

				switch description.Type {
				case "string":
					if strValue, ok := argValue.(string); ok {
						args[argName] = strValue
					} else {
						return nil, fmt.Errorf("argument %s must be a string", argName)
					}
				case "enum":
					if strValue, ok := argValue.(string); ok {
						if !slices.Contains(description.Enum, strValue) {
							return nil, fmt.Errorf("argument %s must be one of %v", argName, description.Enum)
						}
						args[argName] = strValue
					} else {
						return nil, fmt.Errorf("argument %s must be a string", argName)
					}
				case "array":
					if arrValue, ok := argValue.([]any); ok {
						if len(arrValue) > 0 {
							strArr := make([]string, len(arrValue))
							for i, v := range arrValue {
								if str, ok := v.(string); ok {
									strArr[i] = str
								} else {
									return nil, fmt.Errorf("argument %s must be an array of strings", argName)
								}
							}
							args[argName] = strings.Join(strArr, ",")
						}
					} else {
						return nil, fmt.Errorf("argument %s must be an array of strings", argName)
					}
				case "hash":
					if arrValue, ok := argValue.([]any); ok {
						if len(arrValue) > 0 {
							strArr := make([]string, len(arrValue))
							for i, v := range arrValue {
								if str, ok := v.(string); ok {
									// Simple shell escaping: wrap value in single quotes and escape any single quotes inside
									str = "'" + strings.ReplaceAll(str, "'", "'\\''") + "'"
									strArr[i] = str
								} else {
									return nil, fmt.Errorf("argument %s must be an array of strings", argName)
								}
							}
							args[argName] = strings.Join(strArr, " ")
						}
					} else {
						return nil, fmt.Errorf("argument %s must be an array of strings", argName)
					}
				case "number":
					if numValue, ok := argValue.(float64); ok {
						args[argName] = strconv.FormatFloat(numValue, 'f', -1, 64)
					} else {
						return nil, fmt.Errorf("argument %s must be a number", argName)
					}
				case "boolean":
					if boolValue, ok := argValue.(bool); ok {
						args[argName] = strconv.FormatBool(boolValue)
					} else {
						return nil, fmt.Errorf("argument %s must be a boolean", argName)
					}
				default:
					return nil, fmt.Errorf("unsupported argument type %s for argument %s", description.Type, argName)
				}
			}

			// Check for required arguments and fill in defaults
			for argName, description := range cmd.ToolArgs {
				if description.Required {
					if _, ok := args[argName]; !ok {
						return nil, fmt.Errorf("missing required argument %s", argName)
					}
				} else if description.Default != "" {
					if _, ok := args[argName]; !ok {
						args[argName] = description.Default
					}
				}
			}

			// Call the builder function to get the command arguments
			cmdArgs, err := cmd.Builder(args)
			if err != nil {
				return nil, fmt.Errorf("failed to build command: %w", err)
			}

			// Log the command (without the auth token and any secret values)
			if len(cmdArgs) >= 2 && cmdArgs[0] == "secrets" && cmdArgs[1] == "set" {
				redactedCmdArgs := append([]string(nil), cmdArgs...)
				for i, arg := range redactedCmdArgs[2:] {
					if strings.Contains(arg, "=") {
						parts := strings.SplitN(arg, "=", 2)
						redactedCmdArgs[i+2] = parts[0] + "=REDACTED"
					}
				}
				fmt.Fprintf(os.Stderr, "Executing flyctl command: %v\n", redactedCmdArgs)
			} else {
				fmt.Fprintf(os.Stderr, "Executing flyctl command: %v\n", cmdArgs)
			}

			// Hand off request and explicit server tokens. Otherwise the child
			// loads its inherited environment or saved login as usual.
			token := commandAccessToken(ctx, serverToken)
			execCmd, cleanup, err := commandWithAccessToken(flyctl, cmdArgs, token)
			if err != nil {
				return nil, fmt.Errorf("failed to prepare command credentials: %w", err)
			}
			defer cleanup()
			output, err := execCmd.CombinedOutput()
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error executing flyctl: %v\nOutput: %s\n", err, string(output))

				return nil, fmt.Errorf("failed to execute command: %v\nOutput: %s", err, string(output))
			}

			// Return the output as a tool result
			return mcpGo.NewToolResultText(string(output)), nil
		}

		// Register the tool with the server
		toolOptions := []mcpGo.ToolOption{
			mcpGo.WithDescription(cmd.ToolDescription),
		}
		toolOptions = append(toolOptions, toolAccessOptions(cmd.Access)...)

		for argName, arg := range cmd.ToolArgs {
			if arg.Deprecated {
				continue
			}

			options := []mcpGo.PropertyOption{
				mcpGo.Description(arg.Description),
			}

			if arg.Required {
				options = append(options, mcpGo.Required())
			}

			switch arg.Type {
			case "string":
				if arg.Default != "" {
					options = append(options, mcpGo.DefaultString(arg.Default))
				}

				toolOptions = append(toolOptions, mcpGo.WithString(argName, options...))

			case "enum":
				if arg.Default != "" {
					if slices.Contains(arg.Enum, arg.Default) {
						options = append(options, mcpGo.DefaultString(arg.Default))
					} else {
						return fmt.Errorf("invalid default value for argument %s: %s is not in enum %v", argName, arg.Default, arg.Enum)
					}
				}

				if len(arg.Enum) > 0 {
					options = append(options, mcpGo.Enum(arg.Enum...))
				} else {
					return fmt.Errorf("enum argument %s must have at least one value", argName)
				}

				toolOptions = append(toolOptions, mcpGo.WithString(argName, options...))

			case "array":
				schema := map[string]any{"type": "string"}
				options = append(options, mcpGo.Items(schema))

				toolOptions = append(toolOptions, mcpGo.WithArray(argName, options...))

			case "number":
				if arg.Default != "" {
					if defaultValue, err := strconv.ParseFloat(arg.Default, 64); err == nil {
						options = append(options, mcpGo.DefaultNumber(defaultValue))
					} else {
						return fmt.Errorf("invalid default value for argument %s: %v", argName, err)
					}
				}

				toolOptions = append(toolOptions, mcpGo.WithNumber(argName, options...))

			case "boolean":
				if arg.Default != "" {
					if defaultValue, err := strconv.ParseBool(arg.Default); err == nil {
						options = append(options, mcpGo.DefaultBool(defaultValue))
					} else {
						return fmt.Errorf("invalid default value for argument %s: %v", argName, err)
					}
				}

				toolOptions = append(toolOptions, mcpGo.WithBoolean(argName, options...))

			case "hash":
				schema := map[string]any{"type": "string"}
				options = append(options, mcpGo.Items(schema))

				toolOptions = append(toolOptions, mcpGo.WithArray(argName, options...))

			default:
				return fmt.Errorf("unsupported argument type %s for argument %s", arg.Type, argName)
			}
		}

		srv.AddTool(
			mcpGo.NewTool(cmd.ToolName, toolOptions...),
			tool,
		)
	}

	if stream || sse {
		port := flag.GetInt(ctx, "port")
		var start func(string) error
		var err error

		// enable graceful shutdown on signals
		sigc := make(chan os.Signal, 1)
		signal.Notify(sigc,
			syscall.SIGHUP,
			syscall.SIGINT,
			syscall.SIGTERM,
			syscall.SIGQUIT)
		go func() {
			<-sigc
			os.Exit(0)
		}()

		// Function to extract the auth token from the request context
		extractAuthToken := func(ctx context.Context, r *http.Request) context.Context {
			authHeader := r.Header.Get("Authorization")
			if authHeader != "" {
				// Extract the token from the Authorization header
				token := strings.TrimPrefix(authHeader, "Bearer ")
				if token != authHeader { // Ensure it was a Bearer token
					return context.WithValue(ctx, authTokenKey, token)
				}
			}

			return ctx
		}

		if stream {
			fmt.Fprintf(os.Stderr, "Starting flyctl MCP server in streaming mode on port %d...\n", port)
			httpServer := server.NewStreamableHTTPServer(srv)
			server.WithHTTPContextFunc(extractAuthToken)(httpServer)
			start = httpServer.Start
		} else {
			fmt.Fprintf(os.Stderr, "Starting flyctl MCP server in SSE mode on port %d...\n", port)
			sseServer := server.NewSSEServer(srv)
			server.WithSSEContextFunc(extractAuthToken)(sseServer)
			start = sseServer.Start
		}

		if err = start(net.JoinHostPort(flag.GetString(ctx, flagnames.BindAddr), fmt.Sprintf("%d", port))); err != nil {
			return fmt.Errorf("Server error: %v", err)
		}
	} else {
		fmt.Fprintf(os.Stderr, "Starting flyctl MCP server...\n")
		if err := server.ServeStdio(srv); err != nil {
			return fmt.Errorf("Server error: %v", err)
		}
	}

	return nil
}

func localServerMigrationWarning(policy serverPolicy) string {
	warning := "Warning: fly mcp server is deprecated and will be removed; run `fly mcp migrate` to configure supported clients, then remove or disable this local entry after confirming the hosted Fly MCP server works"
	if policy == serverPolicyLegacy {
		warning += ". The legacy default exposes mutating tools; use --read-only or --allow-write explicitly"
	}

	return warning
}

func localProxyArgs(port int, stream bool) []string {
	endpoint := "/sse"
	if stream {
		endpoint = "/mcp"
	}
	args := []string{
		"mcp",
		"proxy",
		"--url",
		fmt.Sprintf("http://127.0.0.1:%d%s", port, endpoint),
	}
	if stream {
		return append(args, "--stream")
	}

	return append(args, "--sse")
}

func localServerArgs(port int, stream bool) []string {
	args := []string{"mcp", "server", "--port", strconv.Itoa(port)}
	if stream {
		return append(args, "--stream")
	}

	return append(args, "--sse")
}

func inspectorServerArgs(policy serverPolicy, port int, stream, sse bool) []string {
	if policy == serverPolicyLegacy {
		policy = serverPolicyReadOnly
	}

	args := []string{"mcp", "server"}
	if stream || sse {
		args = localServerArgs(port, stream)
	}

	return append(args, serverPolicyArgs(policy)...)
}

func commandAccessToken(ctx context.Context, serverToken string) string {
	if token, _ := ctx.Value(authTokenKey).(string); token != "" {
		return token
	}

	return serverToken
}

// commandWithAccessToken passes a token through an owner-only temporary file
// rather than exposing it in the child process's arguments. config.Load removes
// the file as soon as the child consumes it; cleanup covers startup failures.
func commandWithAccessToken(name string, args []string, token string) (*exec.Cmd, func(), error) {
	cmd := exec.Command(name, args...)
	if token == "" {
		cmd.Env = withoutEnv(os.Environ(), config.InternalAccessTokenFileEnvKey)

		return cmd, func() {}, nil
	}

	tokenFile, err := os.CreateTemp("", config.InternalAccessTokenFilePrefix+"*")
	if err != nil {
		return nil, nil, err
	}
	path := tokenFile.Name()
	cleanup := func() {
		_ = tokenFile.Close()
		_ = os.Remove(path)
	}

	if err := tokenFile.Chmod(0o600); err != nil {
		cleanup()

		return nil, nil, err
	}
	if _, err := tokenFile.WriteString(token); err != nil {
		cleanup()

		return nil, nil, err
	}
	if err := tokenFile.Close(); err != nil {
		cleanup()

		return nil, nil, err
	}

	cmd.Env = append(withoutEnv(os.Environ(), config.InternalAccessTokenFileEnvKey), config.InternalAccessTokenFileEnvKey+"="+path)

	return cmd, cleanup, nil
}

func withoutEnv(environ []string, key string) []string {
	prefix := key + "="
	filtered := make([]string, 0, len(environ))
	for _, entry := range environ {
		if !strings.HasPrefix(entry, prefix) {
			filtered = append(filtered, entry)
		}

	}

	return filtered
}

func handoffAccessToken(ctx context.Context) string {
	token := flag.GetString(ctx, flagnames.AccessToken)
	if token != "" {
		return token
	}

	if config.AccessTokenFromFile(ctx) {
		return config.Tokens(ctx).GraphQL()
	}

	return ""
}
