package mcp

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

func (c ConfigPath) windowsClaude() bool {
	return runtime.GOOS == "windows" && c.ToolName == "claude"
}

func localAppDataRoots(home, local string) []string {
	fallback := filepath.Join(home, "AppData", "Local")
	if filepath.IsAbs(local) && !strings.EqualFold(filepath.Clean(local), fallback) {
		return []string{local, fallback}
	}

	return []string{fallback}
}

// A package family includes the publisher. Never write credentials to an
// arbitrary Claude_* directory. Newer builds can move out of LocalCache.
func packagedClaudePaths(root string) []string {
	var paths []string
	for _, family := range []string{"Claude_pzs8sxrjxfjjc", "AnthropicPBC.Claude_fnn82j28hfe8t"} {
		paths = append(paths,
			filepath.Join(root, "Claude-Data", strings.ToLower(family), "claude_desktop_config.json"),
			filepath.Join(root, "Packages", family, "LocalCache", "Roaming", "Claude", "claude_desktop_config.json"))
	}

	return paths
}

// Discovery keeps every existing file, including entries written by older
// flyctl versions. Let each reader report inaccessible files in its usual way.
func (c ConfigPath) sources(home string) []ConfigPath {
	configs := []ConfigPath{c}
	if !c.windowsClaude() {
		return configs
	}
	for _, root := range localAppDataRoots(home, os.Getenv("LOCALAPPDATA")) {
		for _, path := range packagedClaudePaths(root) {
			c.Path = path
			configs = append(configs, c)
		}
	}

	return configs
}

// Resolve Windows installations before creating an app or setting secrets.
// A path supplied with --config skips discovery but still needs a valid file.
func resolveClaudeTargets(home string, configs []ConfigPath) ([]ConfigPath, error) {
	for i, c := range configs {
		if c.windowsClaude() {
			path, err := windowsClaudeTarget(home, os.Getenv("LOCALAPPDATA"), c.Path)
			if err != nil {
				return nil, err
			}
			c.Path = path
			configs[i] = c
		}
		if windowsClaudeFile(c.Path) {
			if _, err := c.serverEntries(); err != nil {
				return nil, err
			}
		}
	}

	return configs, nil
}

func windowsClaudeTarget(home, local, classic string) (string, error) {
	var choices []string
	for _, root := range localAppDataRoots(home, local) {
		files, dirs, err := installedClaudeConfigs(root)
		if err != nil {
			return "", err
		}
		// Updates can leave an empty directory next to the live file.
		// Consult the fallback for a new file only if the primary has no match.
		if len(files) == 0 && len(choices) == 0 {
			files = dirs
		}
		choices = append(choices, files...)
	}
	if len(choices) == 0 {
		return classic, nil
	}

	// Roaming may be an actual install or a stale file written by flyctl.
	if _, err := os.Stat(classic); err == nil {
		choices = append(choices, classic)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if len(choices) > 1 {
		return "", fmt.Errorf("multiple Claude Desktop locations found, use --config <path> instead of --claude: %s", strings.Join(choices, ", "))
	}

	return choices[0], nil
}

func installedClaudeConfigs(root string) (files, dirs []string, err error) {
	for _, path := range packagedClaudePaths(root) {
		dir, err := os.Lstat(filepath.Dir(path))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if !dir.IsDir() {
			return nil, nil, fmt.Errorf("expected a Claude Desktop directory at %s", filepath.Dir(path))
		}
		dirs = append(dirs, path)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, nil, fmt.Errorf("expected a regular Claude Desktop config at %s", path)
		}
		files = append(files, path)
	}

	return files, dirs, nil
}

func windowsClaudeFile(path string) bool {
	return runtime.GOOS == "windows" && strings.EqualFold(filepath.Base(path), "claude_desktop_config.json")
}
