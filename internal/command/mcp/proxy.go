package mcp

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/superfly/flyctl/helpers"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	mcpProxy "github.com/superfly/flyctl/internal/command/mcp/proxy"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagnames"
	flyProxy "github.com/superfly/flyctl/proxy"
)

const (
	inspectorProxyInfoFileEnvKey = "FLYCTL_INTERNAL_MCP_PROXY_INFO_FILE"
	inspectorProxyInfoFilePrefix = "flyctl-mcp-proxy-info-"
	maxInspectorProxyInfoSize    = 64 << 10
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

Entries written by ` + "`fly mcp add`" + ` use ` + "`--auth-from-env`" + ` to read
FLY_MCP_PROXY_BEARER_TOKEN or FLY_MCP_PROXY_USER and FLY_MCP_PROXY_PASSWORD
from the client. Explicit authentication flags take precedence.

With ` + "`--inspector`" + `, it opens the MCP Inspector through ` + "`npx`" + `
instead, which needs Node.js installed.
`
		usage = "proxy"
	)

	cmd := command.New(usage, short, long, runProxy, command.LoadAppNameIfPresent)
	cmd.Args = cobra.ExactArgs(0)

	flag.Add(cmd,
		sharedProxyFlags,
		flag.String{
			Name:        "auth-from-env",
			Description: "Read bearer or basic authentication from the MCP client environment",
		},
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
file, chosen with ` + "`--server`" + ` and a client flag such as ` + "`--claude`" + ` or ` + "`--config`" + `.
Leave either out and it is picked as described in ` + "`fly mcp remove --help`" + `.
Flags such as ` + "`--url`" + ` and ` + "`--bearer-token`" + ` override the values in the
entry. For a server that uses HTTP basic auth, the entry supplies the
user and password unless you override them with ` + "`--user`" + ` and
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
		flag.StringArray{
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
		BearerToken: flag.GetString(ctx, "bearer-token"),
		User:        flag.GetString(ctx, "user"),
		Password:    flag.GetString(ctx, "password"),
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
	handedOffInfo, err := consumeInspectorProxyInfo()
	if err != nil {
		return fmt.Errorf("reading MCP Inspector proxy configuration: %w", err)
	}
	if handedOffInfo != nil {
		proxyInfo = *handedOffInfo
	} else if err := applyProxyEnvAuth(&proxyInfo, flag.FromContext(ctx), nil, os.Getenv); err != nil {
		return err
	}

	return runProxyOrInspect(ctx, proxyInfo, flag.GetBool(ctx, "inspector"))
}

// applyProxyEnvAuth is shared by the running proxy and the inspector. The
// inspector must read the selected file, never the invoking shell's values.
func applyProxyEnvAuth(info *mcpProxy.ProxyInfo, flags, overrides *pflag.FlagSet, lookup func(string) string) error {
	if !flags.Changed("auth-from-env") {
		return nil
	}
	mode, _ := flags.GetString("auth-from-env")
	if mode != "basic" && mode != "bearer" {
		return fmt.Errorf("--auth-from-env must be bearer or basic")
	}
	if info.BearerToken != "" {
		return nil
	}
	// An explicitly cleared value must not be refilled from the environment.
	changed := func(name string) bool {
		return flags.Changed(name) || (overrides != nil && overrides.Changed(name))
	}
	if mode == "bearer" && info.User == "" {
		if !changed("bearer-token") {
			info.BearerToken = lookup(envMCPBearerToken)
		}
		if info.BearerToken == "" {
			return fmt.Errorf("missing %s in MCP client environment", envMCPBearerToken)
		}
		info.Password = ""

		return nil
	}
	if mode == "basic" {
		if info.User == "" && !changed("user") {
			info.User = lookup(envMCPUser)
		}
		if info.Password == "" && !changed("password") {
			info.Password = lookup(envMCPPassword)
		}
	}
	if info.User == "" || info.Password == "" {
		return fmt.Errorf("basic auth requires both a user and a password")
	}

	return nil
}

// Keep the proxy's own values out of child tools. The Inspector uses a
// separate handoff file.
func proxyChildEnv() []string {
	env := os.Environ()
	for _, key := range []string{envMCPBearerToken, envMCPUser, envMCPPassword} {
		env = withoutEnv(env, key)
	}

	return env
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

func mcpProxyInfoFromEntry(entry map[string]any) (mcpProxy.ProxyInfo, error) {
	return proxyInfoWithEntry(mcpProxy.ProxyInfo{Mode: "passthru"}, entry, nil)
}

// Apply explicit inspector options before looking up any missing fields in
// the selected entry. An override can supply an absent client value.
func proxyInfoWithEntry(info mcpProxy.ProxyInfo, entry map[string]any, overrides *pflag.FlagSet) (mcpProxy.ProxyInfo, error) {
	stored, flags, err := parseProxyEntry(entry)
	if err != nil {
		return info, err
	}
	info.Url = cmp.Or(info.Url, stored.Url)
	// For entries using the client environment, clearing an option must
	// override a saved argument too. Legacy entries keep their old fallback.
	authValue := func(name, explicit, saved string) string {
		if flags != nil && flags.Changed("auth-from-env") && overrides != nil && overrides.Changed(name) {
			return explicit
		}

		return cmp.Or(explicit, saved)
	}
	info.BearerToken = authValue("bearer-token", info.BearerToken, stored.BearerToken)
	info.User = authValue("user", info.User, stored.User)
	info.Password = authValue("password", info.Password, stored.Password)
	if flags != nil {
		env, _ := entry["env"].(map[string]any)
		err = applyProxyEnvAuth(&info, flags, overrides, func(name string) string {
			v, _ := env[name].(string)
			return v
		})
	}

	return info, err
}

// Parse the proxy arguments together so a value that looks like a flag is
// consumed by the right option. Keep basic auth out of configExtract, whose
// result is also used by fly mcp list.
func parseProxyEntry(entry map[string]any) (mcpProxy.ProxyInfo, *pflag.FlagSet, error) {
	var info mcpProxy.ProxyInfo
	info.Url, _ = entry["url"].(string)
	info.BearerToken, _ = entry["bearer-token"].(string)

	raw, _ := entry["args"].([]any)
	if len(raw) == 0 {
		return info, nil, nil
	}
	args := make([]string, len(raw))
	for i, value := range raw {
		arg, ok := value.(string)
		if !ok {
			return info, nil, fmt.Errorf("expected strings in MCP client arguments")
		}
		args[i] = arg
	}

	flags := NewProxy().Flags()
	// These are normally inherited from the root command.
	flags.StringP(flagnames.AccessToken, "t", "", "")
	flags.Bool(flagnames.Verbose, false, "")
	flags.Bool(flagnames.Debug, false, "")
	flags.SetOutput(io.Discard)
	parseErr := flags.Parse(args)
	// Other executables use -u and -p for unrelated options. Keep the
	// previous long-form lookup for those entries. The flyctl binary can
	// be renamed, so use the command words after parsing global flags.
	words := flags.Args()
	if len(words) < 2 || words[0] != "mcp" || words[1] != "proxy" {
		entry = withServerMetadata(entry)
		info.Url, _ = entry["url"].(string)
		info.BearerToken, _ = entry["bearer-token"].(string)
		info.User = entryArg(entry, "--user")
		info.Password = entryArg(entry, "--password")

		return info, nil, nil
	}
	if parseErr != nil {
		// Parser diagnostics can include the stored arguments.
		return info, nil, fmt.Errorf("invalid MCP proxy arguments in the client configuration")
	}
	info.User, _ = flags.GetString("user")
	info.Password, _ = flags.GetString("password")
	if flags.Changed("url") {
		info.Url, _ = flags.GetString("url")
	}
	if flags.Changed("bearer-token") {
		info.BearerToken, _ = flags.GetString("bearer-token")
	}

	return info, flags, nil
}

func selectInspectServer(ctx context.Context) (string, []ConfigPath, error) {
	// An explicit file must not silently fall back to another client's entry.
	if flag.IsSpecified(ctx, "config") {
		return selectConfiguredServer(ctx, false)
	}

	return SelectServerAndConfig(ctx, false)
}

func runInspect(ctx context.Context) error {
	proxyInfo := getInfo(ctx)

	server, configPaths, err := selectInspectServer(ctx)
	if err != nil {
		return err
	}

	if len(configPaths) == 1 {
		mcpConfig, err := readServerEntry(configPaths[0], server)
		if err != nil {
			return err
		}

		proxyInfo, err = proxyInfoWithEntry(proxyInfo, mcpConfig, flag.FromContext(ctx))
		if err != nil {
			return err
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

		proxyInfoPath, cleanup, err := writeInspectorProxyInfo(proxyInfo)
		if err != nil {
			return fmt.Errorf("preparing MCP Inspector proxy configuration: %w", err)
		}
		defer cleanup()

		// Launch MCP inspector
		args := []string{"@modelcontextprotocol/inspector@latest"}
		for _, assignment := range inspectorTempEnv(proxyInfoPath) {
			args = append(args, "-e", assignment)
		}
		args = append(args, "-e", inspectorProxyInfoFileEnvKey+"="+proxyInfoPath, flyctl, "mcp", "proxy")
		cmd := exec.Command("npx", args...)
		cmd.Env = withoutEnv(proxyChildEnv(), inspectorProxyInfoFileEnvKey)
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

func writeInspectorProxyInfo(proxyInfo mcpProxy.ProxyInfo) (string, func(), error) {
	data, err := json.Marshal(proxyInfo)
	if err != nil {
		return "", nil, err
	}
	if len(data) > maxInspectorProxyInfoSize {
		return "", nil, fmt.Errorf("MCP Inspector proxy configuration is too large")
	}

	placeholder, err := os.CreateTemp("", inspectorProxyInfoFilePrefix+"*")
	if err != nil {
		return "", nil, err
	}
	path, err := filepath.Abs(placeholder.Name())
	if err != nil {
		_ = placeholder.Close()
		_ = os.Remove(placeholder.Name())

		return "", nil, err
	}
	cleanup := func() {
		_ = placeholder.Close()
		_ = os.Remove(path)
	}
	if err := placeholder.Close(); err != nil {
		cleanup()

		return "", nil, err
	}
	if err := helpers.WriteFileAtomically(path, data, 0o600); err != nil {
		cleanup()

		return "", nil, err
	}

	return path, cleanup, nil
}

// consumeInspectorProxyInfo removes the handoff from this child's environment,
// but leaves the file for sibling proxy processes the Inspector may start after
// a reconnect. The Inspector launcher removes it when npx exits.
func consumeInspectorProxyInfo() (*mcpProxy.ProxyInfo, error) {
	path, ok := os.LookupEnv(inspectorProxyInfoFileEnvKey)
	if !ok {
		return nil, nil
	}
	if err := os.Unsetenv(inspectorProxyInfoFileEnvKey); err != nil {
		return nil, err
	}
	file, info, err := openInspectorProxyInfoFile(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(file, maxInspectorProxyInfoSize+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxInspectorProxyInfoSize || info.Size() > maxInspectorProxyInfoSize {
		return nil, fmt.Errorf("MCP Inspector proxy configuration %q is too large", path)
	}

	var proxyInfo mcpProxy.ProxyInfo
	if err := json.Unmarshal(data, &proxyInfo); err != nil {
		return nil, err
	}

	return &proxyInfo, nil
}

func openInspectorProxyInfoFile(path string) (*os.File, os.FileInfo, error) {
	tempDir, err := filepath.Abs(os.TempDir())
	if err != nil {
		return nil, nil, err
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, nil, fmt.Errorf("invalid MCP Inspector proxy configuration path %q", path)
	}
	if filepath.Dir(path) != tempDir || !strings.HasPrefix(filepath.Base(path), inspectorProxyInfoFilePrefix) {
		return nil, nil, fmt.Errorf("invalid MCP Inspector proxy configuration path %q", path)
	}

	linkInfo, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !linkInfo.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("MCP Inspector proxy configuration %q is not a regular file", path)
	}

	file, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()

		return nil, nil, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(linkInfo, info) {
		_ = file.Close()

		return nil, nil, fmt.Errorf("MCP Inspector proxy configuration %q changed while opening", path)
	}
	if err := validateInspectorProxyInfoPermissions(file, info); err != nil {
		_ = file.Close()

		return nil, nil, err
	}

	return file, info, nil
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

	ports := fmt.Sprintf("0:%s", remotePort)

	flyctl, err := os.Executable()
	if err != nil {
		return "", nil, fmt.Errorf("failed to find executable: %w", err)
	}

	cmd := exec.Command(flyctl, "proxy", ports, remoteHost, "--quiet", "--app", appName)
	cmd.Env = append(withoutEnv(proxyChildEnv(), flyProxy.ReadyAddressEnvKey), flyProxy.ReadyAddressEnvKey+"=1")
	cmd.Stdin = nil
	cmd.Stderr = os.Stderr
	readyReader, err := cmd.StdoutPipe()
	if err != nil {
		return "", nil, fmt.Errorf("preparing fly proxy readiness: %w", err)
	}
	defer readyReader.Close()

	if err := cmd.Start(); err != nil {
		return "", nil, fmt.Errorf("starting fly proxy: %w", err)
	}
	localAddress, err := waitForProxyReady(ctx, readyReader)
	if err != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()

		return "", nil, err
	}

	bindAddr := flag.GetBindAddr(ctx)
	_, localPort, err := net.SplitHostPort(localAddress)
	if err != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()

		return "", nil, fmt.Errorf("invalid fly proxy address %q: %w", localAddress, err)
	}
	port, err := strconv.Atoi(localPort)
	if err != nil || port < 1 || port > 65535 {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()

		return "", nil, fmt.Errorf("invalid fly proxy port %q", localPort)
	}
	parsedURL.Host = net.JoinHostPort(bindAddr, localPort)

	return parsedURL.String(), cmd, nil
}

func waitForProxyReady(ctx context.Context, reader io.Reader) (string, error) {
	type result struct {
		address string
		err     error
	}
	resultc := make(chan result, 1)
	go func() {
		scanner := bufio.NewScanner(reader)
		for scanner.Scan() {
			address, ok := strings.CutPrefix(scanner.Text(), flyProxy.ReadyAddressPrefix)
			if !ok {
				continue
			}
			if address == "" || strings.ContainsAny(address, "\r\n") {
				resultc <- result{err: fmt.Errorf("invalid fly proxy readiness response")}

				return
			}
			resultc <- result{address: address}

			return
		}
		err := scanner.Err()
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		resultc <- result{err: err}
	}()

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case result := <-resultc:
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if result.err != nil {
			return "", fmt.Errorf("reading fly proxy readiness: %w", result.err)
		}

		return result.address, nil
	}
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
