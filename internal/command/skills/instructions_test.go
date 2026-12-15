package skills

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/iostreams"
)

func writeRuleArchive(t *testing.T, home, rule string) {
	t.Helper()
	data := makeTarball(t, []tarEntry{
		{name: "skills-main/plugins/fly/skills/fly/SKILL.md", body: "fly"},
		{name: "skills-main/plugins/fly/instructions.md", body: rule},
	})
	require.NoError(t, os.WriteFile(filepath.Join(home, "skills.tar.gz"), data, 0o600))
}

func TestUniversalAgentInstructions(t *testing.T) {
	ctx, e, flags, _ := skillsTestContext(t)
	writeRuleArchive(t, e.home, "First")
	amp := filepath.Join(e.home, ".config", "amp")
	delta := filepath.Join(e.home, "delta-profile")
	gemini := filepath.Join(e.home, ".gemini")
	t.Setenv("DELTA_CONFIG_DIR", delta)
	writeFiles(t, amp, map[string]string{"AGENTS.md": "My preferences"})
	writeFiles(t, delta, map[string]string{"AGENT.md": "Active", "AGENTS.md": "Fallback"})
	writeFiles(t, gemini, map[string]string{"settings.json": `{"context":{"fileName":["AGENTS.md","GEMINI.md"]}}`})
	tools, err := resolveTools(e.home, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"universal", "amp", "delta", "gemini"}, toolSlugs(tools))
	require.NoError(t, flags.Set("agent", "amp,delta,gemini"))
	require.NoError(t, flags.Set("with-instructions", "true"))
	require.NoError(t, runInstall(ctx))
	require.NoError(t, runInstall(ctx))
	m, err := readManifest(e.configDir)
	require.NoError(t, err)
	require.Len(t, m.Targets, 1)
	require.Len(t, m.Instructions, 3)
	shared := filepath.Join(e.home, ".agents", "skills", "fly", "SKILL.md")
	require.FileExists(t, shared)
	for _, dir := range []string{amp, delta, gemini} {
		require.NoDirExists(t, filepath.Join(dir, "skills"))
	}
	read := func(dir, name string) string {
		data, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		return string(data)
	}
	unsetFlag(t, flags, "with-instructions")
	t.Setenv("DELTA_CONFIG_DIR", filepath.Join(e.home, "different"))
	writeRuleArchive(t, e.home, "Second")
	require.NoError(t, runUpdate(ctx))
	for _, data := range []string{read(amp, "AGENTS.md"), read(delta, "AGENT.md"), read(gemini, "GEMINI.md")} {
		require.Equal(t, 1, strings.Count(data, beginRule))
		require.Contains(t, data, "Second")
	}
	require.Equal(t, "Fallback", read(delta, "AGENTS.md"))
	require.NoError(t, flags.Lookup("agent").Value.(pflag.SliceValue).Replace([]string{"amp"}))
	require.NoError(t, runRemove(ctx))
	require.Equal(t, "My preferences", read(amp, "AGENTS.md"))
	require.FileExists(t, shared)
	require.Contains(t, read(delta, "AGENT.md"), "Second")
	require.NoError(t, flags.Lookup("agent").Value.(pflag.SliceValue).Replace(nil))
	require.NoError(t, runRemove(ctx))
	require.Equal(t, "Active", read(delta, "AGENT.md"))
	require.NoFileExists(t, filepath.Join(gemini, "GEMINI.md"))
	require.NoFileExists(t, shared)
}

func TestLegacyInstructionSharedAcrossSkillsDirectories(t *testing.T) {
	ctx, e, flags, _ := skillsTestContext(t)
	writeRuleArchive(t, e.home, "Rule")
	dir := filepath.Join(e.home, ".codex")
	t.Setenv("DELTA_CONFIG_DIR", dir)
	require.NoError(t, flags.Set("agent", "codex"))
	require.NoError(t, flags.Set("with-instructions", "true"))
	require.NoError(t, runInstall(ctx))
	m, err := readManifest(e.configDir)
	require.NoError(t, err)
	// #6136 recorded the basename, since instructions always sat beside skills.
	m.Agents[filepath.ToSlash(filepath.Join(dir, "skills"))]["codex"] = "AGENTS.md"
	require.NoError(t, m.save(e.configDir))
	agents := flags.Lookup("agent").Value.(pflag.SliceValue)
	require.NoError(t, agents.Replace([]string{"delta"}))
	require.NoError(t, runInstall(ctx))
	require.NoError(t, agents.Replace([]string{"codex"}))
	require.NoError(t, runRemove(ctx))
	require.FileExists(t, filepath.Join(dir, "AGENTS.md"))
	require.NoError(t, agents.Replace(nil))
	require.NoError(t, runRemove(ctx))
	require.NoFileExists(t, filepath.Join(dir, "AGENTS.md"))
}

func TestDeltaPersonalRules(t *testing.T) {
	clearAgentOverrides(t)
	home := profileDir(t.TempDir())
	primary := filepath.Join(home, ".config", "delta")
	fallback := filepath.Join(home, "Library", "Application Support", "delta")
	dirs := deltaDirs(home, "darwin")
	require.Equal(t, []string{primary, fallback}, dirs)
	writeFiles(t, primary, map[string]string{"AGENT.md": " \n", "AGENTS.md": ""})
	writeFiles(t, fallback, map[string]string{"AGENT.md": "Personal"})
	path, err := deltaInstructionPath(dirs)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(fallback, "AGENT.md"), path)
	writeFiles(t, primary, map[string]string{"AGENTS.md": "Primary"})
	path, err = deltaInstructionPath(dirs)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(primary, "AGENTS.md"), path)
	t.Setenv("APPDATA", filepath.Join(home, "roaming"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	require.Equal(t, []string{filepath.Join(home, "roaming", "delta"), primary}, deltaDirs(home, "windows"))
	require.Equal(t, []string{filepath.Join(home, "xdg", "delta")}, deltaDirs(home, "linux"))
	t.Setenv("DELTA_CONFIG_DIR", home)
	require.Equal(t, []string{home}, deltaDirs(home, "darwin"))
}

func TestPreserveOtherAgentRules(t *testing.T) {
	ctx, e, flags, out := skillsTestContext(t)
	writeRuleArchive(t, e.home, "Rule")
	amp := filepath.Join(e.home, ".config", "amp")
	gemini := filepath.Join(e.home, ".gemini")
	writeFiles(t, amp, map[string]string{"AGENT.md": "Existing"})
	require.NoError(t, os.MkdirAll(filepath.Join(gemini, "config"), 0o700))
	tools, err := resolveTools(e.home, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"universal", "antigravity", "amp"}, toolSlugs(tools))
	writeFiles(t, gemini, map[string]string{"settings.json": `{"context":{"fileName":"OTHER.md"}}`})
	require.NoError(t, flags.Set("with-instructions", "true"))
	require.NoError(t, runInstall(ctx))
	require.NoFileExists(t, filepath.Join(amp, "AGENTS.md"))
	require.NoFileExists(t, filepath.Join(gemini, "GEMINI.md"))
	require.Contains(t, out.String(), "context.fileName")
}

func TestInstructionConsent(t *testing.T) {
	for _, choice := range []string{"accept", "decline", "noninteractive", "yes", "explicit false"} {
		t.Run(choice, func(t *testing.T) {
			ctx, e, flags, out := skillsTestContext(t)
			writeRuleArchive(t, e.home, "Fly rule")
			path := filepath.Join(e.home, ".claude", "CLAUDE.md")
			streams := iostreams.FromContext(ctx)
			streams.SetStdinTTY(choice != "noninteractive")
			streams.SetStdoutTTY(true)
			if choice == "yes" {
				require.NoError(t, flags.Set("yes", "true"))
			}
			if choice == "explicit false" {
				require.NoError(t, flags.Set("with-instructions", "false"))
			}
			old := confirmInstructions
			t.Cleanup(func() { confirmInstructions = old })
			calls := 0
			confirmInstructions = func(context.Context, string) (bool, error) {
				calls++
				require.Contains(t, out.String(), "Fly rule")
				require.Contains(t, out.String(), path)
				return choice == "accept", nil
			}
			require.NoError(t, flags.Set("agent", "claude-code,cursor,universal"))
			require.NoError(t, runInstall(ctx))
			if choice == "accept" || choice == "decline" {
				require.Equal(t, 1, calls)
			} else {
				require.Zero(t, calls)
			}
			require.FileExists(t, filepath.Join(e.home, ".claude", "skills", "fly", "SKILL.md"))
			if choice == "accept" {
				require.FileExists(t, path)
			} else {
				require.NoFileExists(t, path)
			}
			require.NoFileExists(t, filepath.Join(e.home, ".cursor", "AGENTS.md"))
			require.NoFileExists(t, filepath.Join(e.home, ".agents", "AGENTS.md"))
		})
	}
}

func TestInstructionLifecycle(t *testing.T) {
	ctx, e, flags, _ := skillsTestContext(t)
	writeRuleArchive(t, e.home, "First\n")
	dir := filepath.Join(e.home, "my-codex")
	t.Setenv("CODEX_HOME", dir)
	const original = "# Mine\r\nNo final newline"
	writeFiles(t, dir, map[string]string{"AGENTS.override.md": original})
	path := filepath.Join(dir, "AGENTS.override.md")
	other := filepath.Join(e.home, ".copilot", "copilot-instructions.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(other), 0o700))
	require.NoError(t, flags.Set("with-instructions", "true"))
	require.NoError(t, runInstall(ctx))
	require.NoError(t, runInstall(ctx))
	require.NoFileExists(t, filepath.Join(dir, "AGENTS.md"))
	require.FileExists(t, other)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	first := original + "\r\n\r\n<!-- flyctl:begin -->\r\nFirst\r\n<!-- flyctl:end -->\r\n"
	require.Equal(t, first, string(data))
	const extra = "\r\nMore user text\r\n"
	require.NoError(t, os.WriteFile(path, []byte(first+extra), 0o600))
	unsetFlag(t, flags, "with-instructions")
	writeRuleArchive(t, e.home, "Second")
	require.NoError(t, runUpdate(ctx))
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, strings.Replace(first, "First", "Second", 1)+extra, string(data))
	require.NoError(t, runRemove(ctx))
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original+extra, string(data))
	require.NoFileExists(t, other)
}

func TestInstructionLocalChangesWin(t *testing.T) {
	for _, content := range []string{"", "my text", beginRule, beginRule + "\ncustom\n" + endRule + "\n", beginRule + "\nFirst\n" + endRule + "\n" + beginRule} {
		t.Run(content, func(t *testing.T) {
			ctx, e, flags, _ := skillsTestContext(t)
			writeRuleArchive(t, e.home, "First")
			require.NoError(t, flags.Set("agent", "codex"))
			require.NoError(t, flags.Set("with-instructions", "true"))
			require.NoError(t, runInstall(ctx))
			path := filepath.Join(e.home, ".codex", "AGENTS.md")
			if content == "" {
				require.NoError(t, os.Remove(path))
			} else {
				require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
			}
			writeRuleArchive(t, e.home, "Second")
			require.NoError(t, flags.Set("force", "true"))
			require.NoError(t, runInstall(ctx))
			require.NoError(t, runUpdate(ctx))
			require.NoError(t, runRemove(ctx))
			if content == "" {
				require.NoFileExists(t, path)
			} else {
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, content, string(data))
			}
		})
	}
}

func TestOpenCodeFallback(t *testing.T) {
	ctx, e, flags, out := skillsTestContext(t)
	t.Setenv("OPENCODE_CONFIG_DIR", "")
	writeRuleArchive(t, e.home, "First")
	writeFiles(t, filepath.Join(e.home, ".claude"), map[string]string{"CLAUDE.md": "Inherited"})
	dir := filepath.Join(e.home, ".config", "opencode")
	t.Setenv("CODEX_HOME", dir)
	require.NoError(t, flags.Set("agent", "opencode,codex"))
	require.NoError(t, flags.Set("with-instructions", "true"))
	require.NoError(t, runInstall(ctx))
	require.NoFileExists(t, filepath.Join(dir, "AGENTS.md"))
	require.Contains(t, out.String(), "fallback")
	writeFiles(t, dir, map[string]string{"AGENTS.md": "Explicit"})
	require.NoError(t, runInstall(ctx))
	data, err := os.ReadFile(filepath.Join(dir, "AGENTS.md"))
	require.NoError(t, err)
	require.Contains(t, string(data), "Explicit\n\n"+beginRule)
}

func TestOpenCodeOverride(t *testing.T) {
	ctx, e, flags, out := skillsTestContext(t)
	writeRuleArchive(t, e.home, "First")
	dir := filepath.Join(e.home, ".config", "opencode")
	override := filepath.Join(e.home, "other")
	t.Setenv("OPENCODE_CONFIG_DIR", override)
	for _, path := range []string{dir, override} {
		writeFiles(t, path, map[string]string{"AGENTS.md": "Existing"})
	}
	require.NoError(t, flags.Set("agent", "opencode"))
	require.NoError(t, flags.Set("with-instructions", "true"))
	require.NoError(t, runInstall(ctx))
	for _, path := range []string{dir, override} {
		data, err := os.ReadFile(filepath.Join(path, "AGENTS.md"))
		require.NoError(t, err)
		require.Equal(t, "Existing", string(data))
	}
	require.Contains(t, out.String(), "OPENCODE_CONFIG_DIR")
}

func TestSharedProfilePreservesPiInstructions(t *testing.T) {
	ctx, e, flags, out := skillsTestContext(t)
	dir := filepath.Join(e.home, "shared")
	t.Setenv("CODEX_HOME", dir)
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	writeFiles(t, dir, map[string]string{"CLAUDE.md": "Existing"})
	writeRuleArchive(t, e.home, "First")
	require.NoError(t, flags.Set("agent", "pi,codex"))
	require.NoError(t, flags.Set("with-instructions", "true"))
	require.NoError(t, runInstall(ctx))
	require.NoFileExists(t, filepath.Join(dir, "AGENTS.md"))
	require.Contains(t, out.String(), "skipped")
	data, err := os.ReadFile(filepath.Join(dir, "CLAUDE.md"))
	require.NoError(t, err)
	require.Contains(t, string(data), "Existing\n\n"+beginRule)
}

func TestSharedProfileAlias(t *testing.T) {
	ctx, e, flags, _ := skillsTestContext(t)
	real, alias := filepath.Join(e.home, "real"), filepath.Join(e.home, "alias")
	require.NoError(t, os.MkdirAll(real, 0o700))
	linkSkill(t, real, alias)
	dir := filepath.Join(real, "config")
	t.Setenv("CODEX_HOME", dir)
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(alias, "config"))
	writeRuleArchive(t, e.home, "First")
	require.NoError(t, flags.Set("agent", "codex,pi"))
	require.NoError(t, flags.Set("with-instructions", "true"))
	require.NoError(t, runInstall(ctx))
	agents := flags.Lookup("agent").Value.(pflag.SliceValue)
	require.NoError(t, agents.Replace([]string{"codex"}))
	require.NoError(t, runRemove(ctx))
	require.FileExists(t, filepath.Join(dir, "AGENTS.md"))
	require.FileExists(t, filepath.Join(dir, "skills", "fly", "SKILL.md"))
	require.NoError(t, agents.Replace([]string{"pi"}))
	require.NoError(t, runRemove(ctx))
	require.NoFileExists(t, filepath.Join(dir, "AGENTS.md"))
}

func TestSharedInstructionDirectory(t *testing.T) {
	for _, other := range []string{"claude-code", "pi"} {
		t.Run(other, func(t *testing.T) {
			ctx, e, flags, _ := skillsTestContext(t)
			dir := filepath.Join(e.home, "shared")
			t.Setenv("CODEX_HOME", dir)
			t.Setenv("CLAUDE_CONFIG_DIR", dir)
			t.Setenv("PI_CODING_AGENT_DIR", dir)
			writeRuleArchive(t, e.home, "First")
			require.NoError(t, flags.Set("agent", other+",codex"))
			require.NoError(t, flags.Set("with-instructions", "true"))
			require.NoError(t, runInstall(ctx))
			if other == "claude-code" {
				require.FileExists(t, filepath.Join(dir, "CLAUDE.md"))
			}
			path := filepath.Join(dir, "AGENTS.md")
			require.FileExists(t, path)
			agents := flags.Lookup("agent").Value.(pflag.SliceValue)
			require.NoError(t, agents.Replace([]string{other}))
			require.NoError(t, runRemove(ctx))
			require.NoFileExists(t, filepath.Join(dir, "CLAUDE.md"))
			require.FileExists(t, path)
			require.FileExists(t, filepath.Join(dir, "skills", "fly", "SKILL.md"))
			writeRuleArchive(t, e.home, "Second")
			require.NoError(t, agents.Replace(nil))
			require.NoError(t, runUpdate(ctx))
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Contains(t, string(data), "Second")
			require.NoError(t, runRemove(ctx))
			require.NoFileExists(t, path)
		})
	}
}

func TestInstructionLineBoundaries(t *testing.T) {
	for _, extra := range []string{"Extra\n", "Extra\r\n"} {
		t.Run(extra, func(t *testing.T) {
			ctx, e, flags, _ := skillsTestContext(t)
			dir := filepath.Join(e.home, ".codex")
			writeFiles(t, dir, map[string]string{"AGENTS.md": "Mine"})
			writeRuleArchive(t, e.home, "First")
			require.NoError(t, flags.Set("with-instructions", "true"))
			require.NoError(t, runInstall(ctx))
			path := filepath.Join(dir, "AGENTS.md")
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, append(data, extra...), 0o600))
			writeRuleArchive(t, e.home, "Second")
			require.NoError(t, runUpdate(ctx))
			data, err = os.ReadFile(path)
			require.NoError(t, err)
			require.Contains(t, string(data), "Second\n")
			require.NoError(t, runRemove(ctx))
			data, err = os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, "Mine\n"+extra, string(data))
		})
	}
}

func TestInstructionSymlinkIsLeftAlone(t *testing.T) {
	ctx, e, flags, _ := skillsTestContext(t)
	writeRuleArchive(t, e.home, "First")
	writeFiles(t, e.home, map[string]string{"mine": "untouched"})
	path := filepath.Join(e.home, ".codex", "AGENTS.md")
	linkSkill(t, filepath.Join(e.home, "mine"), path)
	require.NoError(t, flags.Set("agent", "codex"))
	require.NoError(t, flags.Set("with-instructions", "true"))
	require.ErrorContains(t, runInstall(ctx), "not a regular file")
	_, err := os.Readlink(path)
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "untouched", string(data))
}
