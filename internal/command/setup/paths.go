package setup

import (
	"os"
	"path/filepath"
	"sort"

	"github.com/superfly/flyctl/internal/command/skills"
)

// Config locations follow each client's own documentation.
//
//	CODEX_HOME          replaces ~/.codex, including config.toml
//	                    (https://developers.openai.com/codex/config-advanced)
//	CLAUDE_CONFIG_DIR   replaces ~/.claude
//	                    (https://code.claude.com/docs/en/env-vars).
//	                    ~/.claude.json moves with it to
//	                    $CLAUDE_CONFIG_DIR/.claude.json
//	                    (https://code.claude.com/docs/en/claude-directory:
//	                    "the same applies to .claude.json").
//	COPILOT_HOME        replaces ~/.copilot, including mcp-config.json
//	                    (https://docs.github.com/en/copilot/reference/copilot-cli-reference/cli-config-dir-reference)
//
// OpenCode resolves its global directory with xdg-basedir
// (packages/opencode/src/global/index.ts, and packages/core/src/global.ts on
// current dev): $XDG_CONFIG_HOME/opencode when XDG_CONFIG_HOME is set,
// otherwise ~/.config/opencode. That directory holds the MCP config and the
// skills directory. An existing opencode.jsonc is edited in place.
// Cursor, Factory Droid, Antigravity, and Pi have no confirmed override for
// the global MCP file this command writes.

// opencodeMCPPath edits opencode.jsonc when that file is already present so a
// parallel opencode.json is not created beside it. A fresh install still
// writes opencode.json.
func opencodeMCPPath(home string) string {
	dir := filepath.Join(skills.ConfigDir("XDG_CONFIG_HOME", filepath.Join(home, ".config")), "opencode")
	jsonc := filepath.Join(dir, "opencode.jsonc")
	if isExistingFile(jsonc) {
		return jsonc
	}

	return filepath.Join(dir, "opencode.json")
}

func isExistingFile(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}

	return !info.IsDir()
}

func (c mcpClient) path(home string) string {
	switch c.slug {
	case "claude-code":
		return filepath.Join(skills.ConfigDir("CLAUDE_CONFIG_DIR", home), ".claude.json")
	case "codex":
		return filepath.Join(skills.ConfigDir("CODEX_HOME", filepath.Join(home, ".codex")), "config.toml")
	case "copilot":
		return filepath.Join(skills.ConfigDir("COPILOT_HOME", filepath.Join(home, ".copilot")), "mcp-config.json")
	case "opencode":
		return opencodeMCPPath(home)
	case "gemini":
		return filepath.Join(skills.ConfigDir("GEMINI_CLI_HOME", home), ".gemini", "settings.json")
	default:
		parts := make([]string, 0, len(c.rel)+1)
		parts = append(parts, home)
		parts = append(parts, c.rel...)

		return filepath.Join(parts...)
	}
}

func sortTools(tools []skills.CodingTool) {
	sort.SliceStable(tools, func(i, j int) bool {
		return slugRank(tools[i].Slug) < slugRank(tools[j].Slug)
	})
}

func slugRank(slug string) int {
	for i, known := range skills.KnownAgentSlugs() {
		if known == slug {
			return i
		}
	}

	return len(skills.KnownAgentSlugs())
}
