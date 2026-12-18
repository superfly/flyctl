package setup

import (
	"bytes"
	"io"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
	"github.com/spf13/pflag"
	"github.com/tailscale/hujson"
)

var loopbackMCP = regexp.MustCompile(`^http://(127\.0\.0\.1|localhost):[0-9]+(/mcp|/sse)?$`)

// Match the executable and arguments, never just a server's display name.
// A local proxy could also belong to an unrelated app. Report it only.
func localMCP(entry map[string]any) (local, manual bool) {
	command := stringField(entry, "command")
	args, _ := entry["args"].([]any)
	if parts, ok := entry["command"].([]any); ok && len(parts) > 0 && entry["args"] == nil {
		command, _ = parts[0].(string)
		args = parts[1:]
	}
	cmd := path.Base(strings.ReplaceAll(command, "\\", "/"))
	switch strings.TrimSuffix(strings.ToLower(cmd), ".exe") {
	case "fly", "flyctl":
	default:
		return false, false
	}
	if len(args) < 2 || args[0] != "mcp" {
		return false, false
	}
	if args[1] == "proxy" {
		return false, loopbackProxy(args[2:])
	}
	if args[1] != "server" {
		return false, false
	}
	simple := len(args) == 2 || len(args) == 3 && (args[2] == "--read-only" || args[2] == "--allow-write")
	if !simple || entry["disabled"] == true || entry["enabled"] == false || entry["url"] != nil || entry["serverUrl"] != nil {
		return false, true
	}

	return true, false
}

// Parse options without running the proxy. Values can look like flags and
// diagnostics can contain credentials, so never print parser output or errors.
func loopbackProxy(args []any) bool {
	argv := make([]string, len(args))
	for i, arg := range args {
		value, ok := arg.(string)
		if !ok {
			return false
		}
		argv[i] = value
	}

	flags := pflag.NewFlagSet("proxy", pflag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.ParseErrorsAllowlist.UnknownFlags = true
	addr := flags.String("url", "", "")
	stream := flags.Bool("stream", false, "")
	sse := flags.Bool("sse", false, "")
	flags.StringP("app", "a", "", "")
	flags.StringP("bind-addr", "b", "", "")
	flags.String("instance", "", "")
	flags.String("bearer-token", "", "")
	flags.StringP("user", "u", "", "")
	flags.StringP("password", "p", "", "")
	flags.StringP("access-token", "t", "", "")

	return flags.Parse(argv) == nil && (*stream || *sse) && loopbackMCP.MatchString(*addr)
}

// An existing entry with extra settings (including headers or a command)
// needs human review before it can stand in for a working hosted connection.
func canonicalHosted(c mcpClient, entry map[string]any) bool {
	if c.format == formatTOML {
		return len(entry) == 1 && codexReady(entry)
	}
	actual := mustCompact(entry)
	want, _ := c.entryJSON()

	return jsonEqual(actual, want) || c.slug == "opencode" && jsonEqual(actual, opencodeV2Entry())
}

func readMigrationEntries(data []byte, c mcpClient) (map[string]map[string]any, error) {
	_, body := splitBOM(data)
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, nil
	}
	if c.format == formatTOML {
		var doc struct {
			Servers map[string]map[string]any `toml:"mcp_servers"`
		}
		err := toml.Unmarshal(body, &doc)

		return doc.Servers, err
	}
	root, err := hujson.Parse(body)
	if err != nil || !isObject(&root) || len(membersNamed(&root, c.container)) > 1 {
		return nil, errManualEdit
	}
	container, _, err := locateContainer(&root, c)
	if err != nil || container == nil {
		return nil, err
	}
	if c.slug == "opencode" && len(membersNamed(lastMember(&root, "mcp"), "servers")) > 1 {
		return nil, errManualEdit
	}
	entries := make(map[string]map[string]any)
	for _, m := range container.Value.(*hujson.Object).Members {
		name := memberName(&m)
		if _, dup := entries[name]; dup {
			return nil, errManualEdit
		}
		entry, _ := objectMap(valueBytes(body, &m.Value))
		if obj, ok := m.Value.Value.(*hujson.Object); ok && len(entry) != len(obj.Members) {
			return nil, errManualEdit
		}
		entries[name] = entry
	}

	return entries, nil
}

func removeLocalEntries(data []byte, c mcpClient, names []string) ([]byte, error) {
	bom, body := splitBOM(data)
	if c.format == formatTOML {
		return removeCodexEntries(bom, body, names)
	}
	root, err := hujson.Parse(body)
	if err != nil {
		return nil, err
	}
	_, v2, err := locateContainer(&root, c)
	if err != nil {
		return nil, err
	}
	prefix := "/" + c.container + "/"
	if v2 {
		prefix += "servers/"
	}
	escape := strings.NewReplacer("~", "~0", "/", "~1")
	for _, name := range names {
		patch := mustCompact([]map[string]string{{"op": "remove", "path": prefix + escape.Replace(name)}})
		if err := root.Patch(patch); err != nil {
			return nil, err
		}
	}
	next := root.Pack()
	if err := validateJSON(next); err != nil {
		return nil, err
	}

	return withBOM(bom, next), nil
}

// Only remove standalone tables. Verify that the parsed result differs by
// exactly those entries, including when later tables or dotted keys exist.
func removeCodexEntries(bom, body []byte, names []string) ([]byte, error) {
	var want, got map[string]any
	if err := toml.Unmarshal(body, &want); err != nil {
		return nil, err
	}
	servers, _ := want["mcp_servers"].(map[string]any)
	var parser unstable.Parser
	parser.Reset(body)
	var out []byte
	var skip bool
	var pos int
	for parser.NextExpression() {
		node := parser.Expression()
		switch node.Kind {
		case unstable.Table, unstable.ArrayTable:
			keys := keyParts(node)
			skip = node.Kind == unstable.Table && len(keys) == 2 && keys[0] == "mcp_servers" && slices.Contains(names, keys[1])
			if skip {
				it := node.Key()
				it.Next()
				start := bytes.LastIndexByte(body[:it.Node().Raw.Offset], '\n') + 1
				if start < pos {
					return nil, errManualEdit
				}
				out = append(out, body[pos:start]...)
				delete(servers, keys[1])
			}
		case unstable.KeyValue:
			if skip {
				pos = int(node.Raw.Offset + node.Raw.Length)
			}
		}
	}
	out = append(out, body[pos:]...)
	for _, name := range names {
		if _, ok := servers[name]; ok {
			return nil, errManualEdit
		}
	}
	if parser.Error() != nil || toml.Unmarshal(out, &got) != nil || !reflect.DeepEqual(got, want) {
		return nil, errManualEdit
	}

	return withBOM(bom, out), nil
}
