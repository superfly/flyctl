package skills

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// universalSlug is the catch-all target every install writes to, regardless
// of which coding tools are detected.
const universalSlug = "universal"

// CodingTool is a coding agent that reads skills from a global directory.
type CodingTool struct {
	Slug      string
	Name      string
	Parent    string // directory whose presence means the tool is installed
	sharedDir string // skills directory when separate from the profile
}

// SkillsDir is the directory skills are written into for this tool.
func (t CodingTool) SkillsDir() string {
	if t.sharedDir != "" {
		return t.sharedDir
	}
	return filepath.Join(t.Parent, "skills")
}

// Target is one skills directory an install writes into.
type Target struct {
	Slug      string
	ToolName  string
	SkillsDir string
}

// Key is the manifest key for this target: its skills directory with forward
// slashes, so the manifest is stable across platforms.
func (t Target) Key() string {
	return filepath.ToSlash(t.SkillsDir)
}

// ConfigDir resolves an agent's global directory for skills, instructions and MCP.
func ConfigDir(key, fallback string) string {
	dir := os.Getenv(key)
	if dir == "" {
		return fallback
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return filepath.Clean(dir)
	}

	return abs
}

// defaultTools lists every tool we know how to install into, in display order.
// The universal target comes first and is always selected.
func defaultTools(home string) []CodingTool {
	return []CodingTool{
		{Slug: universalSlug, Name: "Universal (.agents)", Parent: filepath.Join(home, ".agents")},
		{Slug: "claude-code", Name: "Claude Code", Parent: filepath.Join(home, ".claude")},
		{Slug: "codex", Name: "OpenAI Codex", Parent: filepath.Join(home, ".codex")},
		{Slug: "cursor", Name: "Cursor", Parent: filepath.Join(home, ".cursor")},
		{Slug: "opencode", Name: "OpenCode", Parent: filepath.Join(home, ".config", "opencode")},
		{Slug: "copilot", Name: "GitHub Copilot", Parent: filepath.Join(home, ".copilot")},
		{Slug: "factory-droid", Name: "Factory Droid", Parent: filepath.Join(home, ".factory")},
		{Slug: "pi", Name: "Pi", Parent: filepath.Join(home, ".pi", "agent")},
		{Slug: "antigravity", Name: "Antigravity", Parent: filepath.Join(home, ".gemini", "config")},
		{Slug: "amp", Name: "Amp", Parent: filepath.Join(home, ".config", "amp")},
		{Slug: "delta", Name: "Delta", Parent: filepath.Join(home, ".config", "delta")},
		{Slug: "gemini", Name: "Gemini CLI", Parent: filepath.Join(home, ".gemini")},
	}
}

// https://delta.dev/docs/configuration/settings#rules
func deltaDirs(home, platform string) []string {
	if dir := ConfigDir("DELTA_CONFIG_DIR", ""); dir != "" {
		return []string{dir}
	}
	standard := filepath.Join(home, ".config", "delta")
	switch platform {
	case "darwin":
		return []string{standard, filepath.Join(home, "Library", "Application Support", "delta")}
	case "windows":
		if roaming := ConfigDir("APPDATA", ""); roaming != "" {
			return []string{filepath.Join(roaming, "delta"), standard}
		}
		return []string{standard}
	default:
		return []string{filepath.Join(ConfigDir("XDG_CONFIG_HOME", filepath.Join(home, ".config")), "delta")}
	}
}

// Resolve existing ancestors even when the profile itself will be created
// by this install. Aliases must share ownership from the first write.
func profileDir(path string) string {
	dir, tail := path, ""
	for {
		resolved, err := filepath.EvalSymlinks(dir)
		if err == nil {
			return filepath.Join(resolved, tail)
		}
		parent := filepath.Dir(dir)
		if !os.IsNotExist(err) || parent == dir {
			return path
		}
		tail = filepath.Join(filepath.Base(dir), tail)
		dir = parent
	}
}

func codingTools(home string) []CodingTool {
	tools := defaultTools(home)
	for i, tool := range tools {
		switch tool.Slug {
		case "claude-code":
			tools[i].Parent = ConfigDir("CLAUDE_CONFIG_DIR", tool.Parent)
		case "codex":
			tools[i].Parent = ConfigDir("CODEX_HOME", tool.Parent)
		case "copilot":
			tools[i].Parent = ConfigDir("COPILOT_HOME", tool.Parent)
		case "pi":
			tools[i].Parent = ConfigDir("PI_CODING_AGENT_DIR", tool.Parent)
		case "opencode":
			tools[i].Parent = filepath.Join(ConfigDir("XDG_CONFIG_HOME", filepath.Dir(tool.Parent)), "opencode")
		case "amp":
			tools[i].sharedDir = tools[0].SkillsDir()
		case "delta":
			tools[i].sharedDir = tools[0].SkillsDir()
			dirs := deltaDirs(home, runtime.GOOS)
			tools[i].Parent = dirs[0]
			if len(dirs) > 1 && !isDir(dirs[0]) {
				tools[i].Parent = dirs[1]
			}
		case "gemini":
			root := ConfigDir("GEMINI_CLI_HOME", home)
			tools[i].Parent = filepath.Join(root, ".gemini")
			tools[i].sharedDir = filepath.Join(profileDir(filepath.Join(root, ".agents")), "skills")
		}
		tools[i].Parent = profileDir(tools[i].Parent)
	}

	return tools
}

// resolveTools picks the tools to act on. With no filter, the universal target
// plus every tool whose parent directory exists. With a filter, exactly the
// named slugs, in the order given.
func resolveTools(home string, slugs []string) ([]CodingTool, error) {
	all := codingTools(home)

	if len(slugs) == 0 {
		var detected []CodingTool
		defaults := defaultTools(home)
		for i, tool := range all {
			// Antigravity alone also creates ~/.gemini, with just config/.
			if tool.Slug == "gemini" && !geminiProfile(tool.Parent) && !geminiProfile(defaults[i].Parent) {
				continue
			}
			if tool.Slug == universalSlug || isDir(tool.Parent) || isDir(defaults[i].Parent) {
				detected = append(detected, tool)
			}
		}

		return detected, nil
	}

	var selected []CodingTool
	seen := map[string]bool{}
	for _, slug := range slugs {
		slug = strings.TrimSpace(slug)
		if seen[slug] {
			continue
		}
		var found *CodingTool
		for i := range all {
			if all[i].Slug == slug {
				found = &all[i]
				break
			}
		}
		if found == nil {
			return nil, fmt.Errorf("unknown agent %q\n\nValid agents: %s", slug, strings.Join(toolSlugs(all), ", "))
		}
		seen[slug] = true
		selected = append(selected, *found)
	}

	return selected, nil
}

func geminiProfile(dir string) bool {
	entries, err := os.ReadDir(dir)
	return err == nil && (len(entries) != 1 || entries[0].Name() != "config")
}

// KnownAgentSlugs is every agent slug fly skills and fly setup agent accept,
// in display order.
func KnownAgentSlugs() []string {
	return toolSlugs(defaultTools(""))
}

// ResolveTools picks the tools to act on. With no slugs, the universal target
// plus every tool whose parent directory exists. With slugs, exactly those
// agents, in the order given.
func ResolveTools(home string, slugs []string) ([]CodingTool, error) {
	return resolveTools(home, slugs)
}

// BuildTargets maps tools to the skills directories an install writes into.
func BuildTargets(tools []CodingTool) []Target {
	return buildTargets(tools)
}

func toolSlugs(tools []CodingTool) []string {
	slugs := make([]string, 0, len(tools))
	for _, tool := range tools {
		slugs = append(slugs, tool.Slug)
	}
	return slugs
}

func buildTargets(tools []CodingTool) []Target {
	targets := make([]Target, 0, len(tools))
	for _, tool := range tools {
		targets = append(targets, Target{
			Slug:      tool.Slug,
			ToolName:  tool.Name,
			SkillsDir: tool.SkillsDir(),
		})
	}

	return targets
}

// toolNameForKey maps a manifest target key back to a tool name, falling back
// to the path itself for targets we no longer recognise.
func toolNameForKey(home, key string) string {
	for _, tool := range codingTools(home) {
		if filepath.ToSlash(tool.SkillsDir()) == key {
			return tool.Name
		}
	}

	return key
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	return keys
}
