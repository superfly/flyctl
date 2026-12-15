package skills

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
