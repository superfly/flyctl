package skills

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/superfly/flyctl/helpers"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/iostreams"
)

const (
	beginRule = "<!-- flyctl:begin -->"
	endRule   = "<!-- flyctl:end -->"
)

var confirmInstructions = prompt.Confirm

func InstructionsFlag() flag.Bool {
	return flag.Bool{Name: "with-instructions", Description: "Add Fly.io guidance to supported agents' global instruction files without a separate prompt (not implied by --yes)"}
}

// Remember the separator so removal restores a missing final newline.
type instructionRecord struct {
	Hash      string `json:"hash"`
	Separator string `json:"separator,omitempty"`
	Created   bool   `json:"created,omitempty"`
}

func (t Target) instructionName() string {
	switch t.Slug {
	case "claude-code":
		return "CLAUDE.md"
	case "copilot":
		return "copilot-instructions.md"
	case "codex", "pi":
		// Don't shadow an existing global instructions file.
		names := []string{"AGENTS.override.md", "AGENTS.md"}
		if t.Slug == "pi" {
			names = append(names, "AGENTS.MD", "CLAUDE.md", "CLAUDE.MD")
		}
		for _, name := range names {
			if _, err := os.Lstat(filepath.Join(filepath.Dir(t.SkillsDir), name)); !os.IsNotExist(err) {
				return name
			}
		}

		return "AGENTS.md"
	case "opencode", "factory-droid", "antigravity":
		return "AGENTS.md"
	}

	return ""
}

func instructionPath(t Target, name string) (string, error) {
	switch name {
	case "AGENTS.md", "AGENTS.override.md", "AGENTS.MD", "CLAUDE.md", "CLAUDE.MD", "copilot-instructions.md":
		return filepath.Join(filepath.Dir(t.SkillsDir), name), nil
	default:
		return "", fmt.Errorf("invalid instruction filename %q", name)
	}
}

type instructionDestination struct {
	path string
	skip string
}

func instructionConflict(t Target, path, openCodeDir string) string {
	if t.Slug == "opencode" && os.Getenv("OPENCODE_CONFIG_DIR") != "" {
		return "skipped because OPENCODE_CONFIG_DIR is set"
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		return ""
	}
	if t.Slug == "opencode" || (filepath.Dir(path) == openCodeDir && filepath.Base(path) == "AGENTS.md") {
		return "skipped to preserve the CLAUDE.md fallback"
	}
	// A new AGENTS.md can mask another agent's existing instructions, even
	// when that agent wasn't selected for this install.
	if filepath.Base(path) == "AGENTS.md" {
		for _, name := range []string{"AGENTS.MD", "CLAUDE.md", "CLAUDE.MD"} {
			if _, err := os.Lstat(filepath.Join(filepath.Dir(path), name)); !os.IsNotExist(err) {
				return "skipped to avoid hiding " + name
			}
		}
	}

	return ""
}

// Only an explicit opt-in or the separate default-no prompt authorizes new
// blocks. Updates operate on existing receipts, never on newly detected agents.
func instructionPlan(ctx context.Context, home string, targets []Target, m *Manifest, body string, update, quiet bool) (map[Target]instructionDestination, error) {
	streams := iostreams.FromContext(ctx)
	explicit := flag.GetBool(ctx, "with-instructions")
	if !update && !explicit && (quiet || flag.GetYes(ctx) || !streams.IsInteractive() || flag.IsSpecified(ctx, "with-instructions")) {
		return nil, nil
	}
	if body == "" {
		if explicit {
			return nil, errors.New("this skills revision has no Fly instructions")
		}
		return nil, nil
	}
	if !utf8.ValidString(body) || strings.Contains(body, "<!-- flyctl:") || strings.ContainsFunc(body, func(r rune) bool {
		return r != '\n' && r != '\t' && !unicode.IsPrint(r)
	}) {
		return nil, errors.New("invalid Fly instructions in skills archive")
	}
	xdg := ConfigDir("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	openCodeDir := profileDir(ConfigDir("OPENCODE_CONFIG_DIR", filepath.Join(xdg, "opencode")))
	paths := make(map[Target]instructionDestination)
	preview := make(map[string]bool)
	for _, t := range targets {
		name := m.Agents[t.Key()][t.Slug]
		if name == "" && !update {
			name = t.instructionName()
		}
		if name != "" {
			path, err := instructionPath(t, name)
			if err != nil {
				return nil, err
			}
			if _, tracked := m.Instructions[filepath.ToSlash(path)]; update && !tracked {
				continue
			}
			if reason := instructionConflict(t, path, openCodeDir); reason != "" {
				paths[t] = instructionDestination{skip: reason}
				continue
			}
			paths[t] = instructionDestination{path: path}
			preview[path] = true
		}
	}
	if update || explicit || len(preview) == 0 {
		return paths, nil
	}
	fmt.Fprintf(streams.Out, "\n%s\n\nGlobal instruction files (managed by fly skills update and remove):\n", body)
	for _, path := range sortedKeys(preview) {
		fmt.Fprintf(streams.Out, "  %s\n", path)
	}
	ok, err := confirmInstructions(ctx, "Add Fly.io guidance to your agent instruction files?")
	if prompt.IsNonInteractive(err) {
		return nil, nil
	}
	if !ok || err != nil {
		return nil, err
	}

	return paths, nil
}

// An empty body removes only a matching, previously recorded block. A local
// deletion, ambiguous markers or an untracked block always wins, even with --force.
func (m *Manifest) applyInstructions(t Target, path, body string) (string, error) {
	key := filepath.ToSlash(path)
	rec, tracked := m.Instructions[key]
	if !tracked && body == "" {
		return "kept untracked file", nil
	}
	parent, err := os.Lstat(filepath.Dir(path))
	if os.IsNotExist(err) && tracked {
		return "kept local changes", nil
	}
	if err != nil {
		return "", err
	}
	if !parent.IsDir() {
		return "", fmt.Errorf("not a regular directory: %s", filepath.Dir(path))
	}
	info, err := os.Lstat(path)
	missing := os.IsNotExist(err)
	if missing && t.Slug == "opencode" {
		return "skipped to preserve the CLAUDE.md fallback", nil
	}
	if err != nil && !missing {
		return "", err
	}
	mode := os.FileMode(0o600)
	var original string
	if !missing {
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("not a regular file: %s", path)
		}
		mode = info.Mode().Perm()
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		original = string(data)
	}
	nl := "\n"
	before, after := original, ""
	if tracked {
		if strings.Contains(original, endRule+"\r\n") {
			nl = "\r\n"
		}
		start := strings.Index(original, rec.Separator+beginRule)
		end := strings.Index(original, endRule+nl)
		if start < 0 || end < start || strings.Count(original, "<!-- flyctl:") != 2 {
			return "kept local changes", nil
		}
		end += len(endRule + nl)
		if archiveSHA256([]byte(original[start:end])) != rec.Hash {
			return "kept local changes", nil
		}
		before, after = original[:start], original[end:]
	} else {
		if strings.Contains(original, "<!-- flyctl:") || !utf8.ValidString(original) || strings.ContainsRune(original, 0) {
			return "kept unrecognized content", nil
		}
		rec = instructionRecord{Created: missing}
		if strings.Contains(original, "\r\n") {
			nl = "\r\n"
		}
		if original != "" && !strings.HasSuffix(original, nl+nl) {
			rec.Separator = nl
			if !strings.HasSuffix(original, nl) {
				rec.Separator += nl
			}
		}
	}
	block := ""
	if body != "" {
		block = rec.Separator + beginRule + nl + strings.ReplaceAll(body, "\n", nl) + nl + endRule + nl
	} else if before != "" && after != "" && !strings.HasSuffix(before, "\n") && !strings.HasPrefix(after, "\n") && !strings.HasPrefix(after, "\r\n") {
		block = nl
	}
	next := before + block + after
	if next == original {
		return "already up to date", nil
	}
	// Don't replace a file another writer created or edited during the merge.
	current, err := os.Lstat(path)
	unchanged := missing && os.IsNotExist(err)
	if !missing && err == nil {
		unchanged = os.SameFile(info, current) && info.Size() == current.Size() && info.ModTime().Equal(current.ModTime())
	}
	if !unchanged {
		return "", fmt.Errorf("%s changed during setup; retry", path)
	}
	if next == "" && rec.Created {
		err = os.Remove(path)
	} else {
		err = helpers.WriteFileAtomically(path, []byte(next), mode)
	}
	if err != nil {
		return "", err
	}
	if body == "" {
		return "removed", nil
	}
	if m.Instructions == nil {
		m.Instructions = make(map[string]instructionRecord)
	}
	rec.Hash = archiveSHA256([]byte(block))
	m.Instructions[key] = rec
	if tracked {
		return "updated", nil
	}

	return "installed", nil
}
