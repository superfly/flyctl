package mcp

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	mcpProxy "github.com/superfly/flyctl/internal/command/mcp/proxy"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagnames"
)

var sharedProxyFlags = flag.Set{
	flag.App(),

	flag.String{
		Name:        "url",
		Description: "URL of the MCP wrapper server",
	},
	flag.String{
		Name:        "bearer-token",
		Description: "Bearer token to authenticate with",
	},
	flag.String{
		Name:        "user",
		Description: "User to authenticate with",
		Shorthand:   "u",
	},
	flag.String{
		Name:        "password",
		Description: "Password to authenticate with",
		Shorthand:   "p",
	},
	flag.String{
		Name:        flagnames.BindAddr,
		Shorthand:   "b",
		Default:     "127.0.0.1",
		Description: "Local address to bind to",
	},
	flag.String{
		Name:        "instance",
		Description: "Use fly-force-instance-id to connect to a specific instance",
	},
	flag.Bool{
		Name:        "sse",
		Description: "Use Server-Sent Events (SSE) for the MCP connection",
	},
	flag.Bool{
		Name:        "stream",
		Description: "Use streaming for the MCP connection",
	},
	flag.Int{
		Name:        "timeout",
		Description: "Timeout in seconds for the MCP connection",
	},
	flag.Bool{
		Name:        "ping",
		Description: "Enable ping for the MCP connection",
	},
}

func NewProxy() *cobra.Command {
	const (
		short = "[experimental] Start an MCP proxy client"
		long  = `Connect a local stdio MCP client to a remote MCP server over HTTP. MCP
clients run this command from the entries ` + "`fly mcp add`" + ` writes; you
rarely run it by hand.

The server URL comes from ` + "`--url`" + `, or else from the public URL of the
app in fly.toml. For a .internal or .flycast URL, or when ` + "`--app`" + ` is
set, the connection goes through ` + "`fly proxy`" + ` over WireGuard, which
supports only http:// URLs. Requests are passed through as is unless you
choose ` + "`--sse`" + ` or ` + "`--stream`" + `.

With ` + "`--inspector`" + `, it opens the MCP Inspector through ` + "`npx`" + `
instead, which needs Node.js installed.

The credential can also come from FLY_MCP_BEARER_TOKEN, or FLY_MCP_USER and
FLY_MCP_PASSWORD; flags take precedence over the environment.
`
		usage = "proxy"
	)

	cmd := command.New(usage, short, long, runProxy, command.LoadAppNameIfPresent)
	cmd.Args = cobra.ExactArgs(0)

	flag.Add(cmd,
		sharedProxyFlags,
		flag.Bool{
			Name:        "inspector",
			Description: "Launch MCP inspector: a developer tool for testing and debugging MCP servers",
			Default:     false,
			Shorthand:   "i",
		},
	)

	return cmd
}

func NewInspect() *cobra.Command {
	const (
		short = "[experimental] Inspect an MCP server with the MCP Inspector"
		long  = `Open the MCP Inspector, a tool for testing and debugging MCP servers,
connected to a remote MCP server through ` + "`fly mcp proxy`" + `. The Inspector
runs through ` + "`npx`" + `, which needs Node.js installed.

The URL and bearer token are read from an entry in an MCP client config
file, chosen with ` + "`--server`" + ` and one client flag (such as ` + "`--claude`" + `).
Leave either out and it is picked as described in ` + "`fly mcp remove --help`" + `.
Flags such as ` + "`--url`" + ` and ` + "`--bearer-token`" + ` override the values in the
entry. For a server that uses HTTP basic auth, pass ` + "`--user`" + ` and
` + "`--password`" + `.
`
		usage = "inspect"
	)

	cmd := command.New(usage, short, long, runInspect, command.LoadAppNameIfPresent)
	cmd.Args = cobra.ExactArgs(0)

	flag.Add(cmd,
		sharedProxyFlags,
		flag.String{
			Name:        "server",
			Description: "Name of the MCP server in the MCP client configuration",
		},
		flag.String{
			Name:        "config",
			Description: "Path to the MCP client configuration file",
		},
	)

	for client, name := range McpClients {
		flag.Add(cmd,
			flag.Bool{
				Name:        client,
				Description: "Use the configuration for " + name + " client",
			},
		)
	}

	return cmd
}

func getInfo(ctx context.Context) mcpProxy.ProxyInfo {
	proxyInfo := mcpProxy.ProxyInfo{
		Url:         flag.GetString(ctx, "url"),
		BearerToken: firstNonEmpty(flag.GetString(ctx, "bearer-token"), os.Getenv(envMCPBearerToken)),
		User:        firstNonEmpty(flag.GetString(ctx, "user"), os.Getenv(envMCPUser)),
		Password:    firstNonEmpty(flag.GetString(ctx, "password"), os.Getenv(envMCPPassword)),
		Instance:    flag.GetString(ctx, "instance"),
		Mode:        "passthru", // Default mode is passthru
		Timeout:     flag.GetInt(ctx, "timeout"),
		Ping:        flag.GetBool(ctx, "ping"),
	}

	if flag.GetBool(ctx, "sse") {
		proxyInfo.Mode = "sse"
	} else if flag.GetBool(ctx, "stream") {
		proxyInfo.Mode = "stream"
	}

	return proxyInfo
}

func runProxy(ctx context.Context) error {
	proxyInfo := getInfo(ctx)

	return runProxyOrInspect(ctx, proxyInfo, flag.GetBool(ctx, "inspector"))
}

// entryArg returns the value of a flag in the args of an MCP client
// configuration entry. The user and password are read this way rather than in
// configExtract, whose result `fly mcp list` prints.
func entryArg(entry map[string]any, name string) string {
	args, _ := entry["args"].([]any)
	for i, arg := range args {
		if arg == name && i+1 < len(args) {
			value, _ := args[i+1].(string)

			return value
		}
	}

	return ""
}

// firstNonEmpty returns the first value that is not blank. Flags win over the
// environment, so callers pass the flag first.
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}

	return ""
}

// entryEnv returns a value from the env block of an MCP client configuration
// entry. New entries carry credentials there so they never appear in the
// arguments of the spawned proxy.
func entryEnv(entry map[string]any, name string) string {
	env, _ := entry["env"].(map[string]any)

	value, _ := env[name].(string)

	return value
}

func runInspect(ctx context.Context) error {
	proxyInfo := getInfo(ctx)

	server, configPaths, err := SelectServerAndConfig(ctx, false)
	if err != nil {
		return err
	}

	if len(configPaths) == 1 {
		mcpConfig, err := configExtract(configPaths[0], server)
		if err != nil {
			return err
		}

		if proxyInfo.Url == "" {
			proxyInfo.Url, _ = mcpConfig["url"].(string)
		}
		if proxyInfo.BearerToken == "" {
			proxyInfo.BearerToken, _ = mcpConfig["bearer-token"].(string)
			if proxyInfo.BearerToken == "" {
				proxyInfo.BearerToken = entryEnv(mcpConfig, envMCPBearerToken)
			}
		}
		if proxyInfo.User == "" {
			proxyInfo.User = firstNonEmpty(entryArg(mcpConfig, "--user"), entryEnv(mcpConfig, envMCPUser))
		}
		if proxyInfo.Password == "" {
			proxyInfo.Password = firstNonEmpty(entryArg(mcpConfig, "--password"), entryEnv(mcpConfig, envMCPPassword))
		}
	} else if len(configPaths) > 1 {
		return fmt.Errorf("multiple MCP client configuration files specified. Please specify at most one")
	}

	return runProxyOrInspect(ctx, proxyInfo, true)
}

func runProxyOrInspect(ctx context.Context, proxyInfo mcpProxy.ProxyInfo, inspect bool) error {

	// If no URL is provided, try to get it from the app config
	// If that fails, return an error
	if proxyInfo.Url == "" {
		appConfig := appconfig.ConfigFromContext(ctx)

		if appConfig != nil {
			appUrl := appConfig.URL()
			if appUrl != nil {
				proxyInfo.Url = appUrl.String()
			}
		}

		if proxyInfo.Url == "" {
			log.Fatal("The app config could not be found and no URL was provided")
		}
	}

	if inspect {
		flyctl, err := os.Executable()
		if err != nil {
			return fmt.Errorf("failed to find executable: %w", err)
		}

		args := []string{"@modelcontextprotocol/inspector@latest", flyctl, "mcp", "proxy", "--url", proxyInfo.Url}

		if proxyInfo.BearerToken != "" {
			args = append(args, "--bearer-token", proxyInfo.BearerToken)
		}
		if proxyInfo.User != "" {
			args = append(args, "--user", proxyInfo.User)
		}
		if proxyInfo.Password != "" {
			args = append(args, "--password", proxyInfo.Password)
		}
		if proxyInfo.Instance != "" {
			args = append(args, "--instance", proxyInfo.Instance)
		}
		switch proxyInfo.Mode {
		case "sse":
			args = append(args, "--sse")
		case "stream":
			args = append(args, "--stream")
		}
		if proxyInfo.Timeout > 0 {
			args = append(args, "--timeout", fmt.Sprintf("%d", proxyInfo.Timeout))
		}
		if proxyInfo.Ping {
			args = append(args, "--ping")
		}

		// Launch MCP inspector
		cmd := exec.Command("npx", args...)
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("failed to launch MCP inspector: %w", err)
		}

		return nil
	}

	url, proxyCmd, err := resolveProxy(ctx, proxyInfo.Url)
	if err != nil {
		log.Fatalf("Error resolving proxy URL: %v", err)
	}

	proxyInfo.Url = url

	// Configure logging to go to stderr only
	log.SetOutput(os.Stderr)

	if flag.GetBool(ctx, "sse") {
		proxyInfo.Mode = "sse"
	} else if flag.GetBool(ctx, "stream") {
		proxyInfo.Mode = "stream"
	}

	if proxyInfo.Mode == "passthru" {
		fmt.Fprintf(os.Stderr, "Starting MCP proxy passthru mode for URL: %s\n", proxyInfo.Url)
		err = mcpProxy.Passthru(proxyInfo)
	} else {
		fmt.Fprintf(os.Stderr, "Starting MCP proxy in %s mode for URL: %s\n", proxyInfo.Mode, proxyInfo.Url)
		err = mcpProxy.Replay(ctx, proxyInfo)
	}

	if err != nil {
		log.Fatal(err)
	}

	// Kill the proxy process if it was started
	if proxyCmd != nil {
		if err := proxyCmd.Process.Kill(); err != nil {
			log.Printf("Error killing proxy process: %v", err)
		}
		proxyCmd.Wait()
	}

	return nil
}

// resolveProxy starts the proxy process and returns the new URL
func resolveProxy(ctx context.Context, originalUrl string) (string, *exec.Cmd, error) {
	appName := flag.GetString(ctx, "app")

	parsedURL, err := url.Parse(originalUrl)
	if err != nil {
		return "", nil, fmt.Errorf("error parsing URL: %w", err)
	}

	// If the app name is not provided, try to extract it from the URL
	if appName == "" {
		hostname := parsedURL.Hostname()
		if strings.HasSuffix(hostname, ".internal") || strings.HasSuffix(hostname, ".flycast") {
			// Split the hostname by dots
			parts := strings.Split(hostname, ".")

			// The app name should be the part before the last segment (internal or flycast)
			if len(parts) >= 2 {
				appName = parts[len(parts)-2]
			} else {
				return originalUrl, nil, nil
			}
		} else {
			return originalUrl, nil, nil
		}
	}

	if parsedURL.Scheme != "http" {
		return "", nil, fmt.Errorf("unsupported URL scheme: %s", parsedURL.Scheme)
	}

	// get an available port on the local machine
	localPort, err := getAvailablePort()
	if err != nil {
		return "", nil, fmt.Errorf("error getting available port: %w", err)
	}

	remoteHost := parsedURL.Hostname()

	remotePort := parsedURL.Port()
	if remotePort == "" {
		switch parsedURL.Scheme {
		case "http":
			remotePort = "80"
		case "https":
			remotePort = "443"
		}
	}

	ports := fmt.Sprintf("%d:%s", localPort, remotePort)

	flyctl, err := os.Executable()
	if err != nil {
		return "", nil, fmt.Errorf("failed to find executable: %w", err)
	}

	cmd := exec.Command(flyctl, "proxy", ports, remoteHost, "--quiet", "--app", appName)
	cmd.Stdin = nil
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		log.Fatalf("Error running subprocess: %v", err)
	}

	bindAddr := flag.GetBindAddr(ctx)

	parsedURL.Host = net.JoinHostPort(bindAddr, fmt.Sprintf("%d", localPort))

	return parsedURL.String(), cmd, nil
}

// getAvailablePort finds an available port on the local machine
func getAvailablePort() (int, error) {
	addr, err := net.ResolveTCPAddr("tcp", "localhost:0")

	if err != nil {
		return 0, err
	}

	listener, err := net.ListenTCP("tcp", addr)

	if err != nil {
		return 0, err
	}

	defer listener.Close()

	return listener.Addr().(*net.TCPAddr).Port, nil
}
