package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/superfly/flyctl/helpers"
)

// LegacyMCPConfig describes a file written by fly mcp server.
type LegacyMCPConfig struct {
	Client, Path, Container string
}

// MCPMigration is a preview of one file change. Never serialize file contents.
type MCPMigration struct {
	Client  string   `json:"client"`
	Source  string   `json:"source"`
	Entries []string `json:"entries,omitempty"`
	Manual  []string `json:"manual_entries,omitempty"`
	Target  string   `json:"target,omitempty"`
	Action  string   `json:"action"`
	Detail  string   `json:"detail,omitempty"`
	Backup  string   `json:"backup,omitempty"`

	home           string
	source, target migrationFile
	next           []byte
}

type migrationFile struct {
	path, resolved string
	data           []byte
}

func snapshot(home, path string) (migrationFile, error) {
	f := migrationFile{path: path}
	resolved, _, err := resolveWriteTarget(path)
	if err != nil {
		return f, err
	}
	if err := requireContained(home, path, resolved); err != nil {
		return f, err
	}
	f.resolved = resolved
	info, err := os.Lstat(resolved)
	if errors.Is(err, os.ErrNotExist) {
		return f, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return f, errors.New("cannot read a regular config file")
	}
	f.data, err = os.ReadFile(resolved)

	return f, err
}

func (f migrationFile) unchanged(home string) bool {
	now, err := snapshot(home, f.path)
	return err == nil && now.resolved == f.resolved && (now.data == nil) == (f.data == nil) && bytes.Equal(now.data, f.data)
}

// PlanMCPMigration also checks the current agent paths. In particular the
// old Cursor writer and the current Cursor reader use different files.
func PlanMCPMigration(home string, legacy []LegacyMCPConfig, agent string, remove bool) ([]MCPMigration, error) {
	plans := []MCPMigration{}
	known := false
	for _, c := range mcpClients {
		if agent != "" && agent != c.slug {
			continue
		}
		known = true
		legacy = append(legacy, LegacyMCPConfig{Client: c.slug, Path: c.path(home), Container: c.container})
	}
	for _, src := range legacy {
		if agent != "" && agent != src.Client {
			continue
		}
		known = true
		plan := MCPMigration{home: home, Client: src.Client, Source: src.Path}
		plan.inspect(src.Container, remove)
		if len(plan.Manual) > 0 {
			if plan.Detail != "" {
				plan.Detail += " "
			}
			plan.Detail += "Check the custom or loopback entries manually. If they use the local Fly server, connect to https://mcp.fly.io with OAuth and verify access before removing them and any saved tokens."
		}
		if plan.Action == "add" && slices.ContainsFunc(plans, func(prev MCPMigration) bool { return prev.Action == "add" && prev.Target == plan.Target }) {
			plan.Action, plan.next = "shared", nil
		}
		if plan.Action != "" {
			plans = append(plans, plan)
		}
	}
	if !known {
		return nil, fmt.Errorf("unknown MCP client %q", agent)
	}

	return plans, nil
}

func (p *MCPMigration) inspect(container string, remove bool) {
	var err error
	p.source, err = snapshot(p.home, p.Source)
	if err != nil {
		p.Action, p.Detail = "error", err.Error()
		return
	}
	if len(p.source.data) == 0 {
		return
	}

	c, supported := clientFor(p.Client)
	if !supported {
		c.container = container
	}
	entries, err := readMigrationEntries(p.source.data, c)
	if err != nil {
		p.Action, p.Detail = "error", "Cannot safely parse this config. Check its syntax and duplicate keys."
		return
	}
	for name, entry := range entries {
		local, manual := localMCP(entry)
		if manual {
			p.Action = "manual"
			p.Manual = append(p.Manual, name)
		}
		if local {
			p.Entries = append(p.Entries, name)
		}
	}
	slices.Sort(p.Manual)
	if len(p.Entries) == 0 {
		return
	}
	slices.Sort(p.Entries)
	if !supported {
		p.Action, p.Detail = "manual", "Add https://mcp.fly.io in a client with Streamable HTTP and OAuth. After verification, disable the local entry."
		if p.Client == "claude" {
			p.Detail = "In Claude Desktop, add https://mcp.fly.io as a custom web connector. Verify it before disabling the local entry."
		}
		return
	}

	p.Target = c.path(p.home)
	p.target = p.source
	if p.Target != p.Source {
		p.target, err = snapshot(p.home, p.Target)
		if err != nil {
			p.Action, p.Detail = "error", err.Error()
			return
		}
		entries, err = readMigrationEntries(p.target.data, c)
		if err != nil {
			p.Action, p.Detail = "error", "Cannot safely parse the hosted destination."
			return
		}
	}
	if fly, exists := entries[mcpServerName]; exists {
		if !canonicalHosted(c, fly) {
			p.Action, p.Detail = "conflict", "The 'fly' entry is already in use. Review or rename it and retry."
			return
		}
		if !remove {
			p.Action = "configured"
			return
		}
		p.Action = "remove"
		p.next, err = removeLocalEntries(p.source.data, c, p.Entries)
		if err != nil {
			p.Action, p.Detail = "manual", "Remove the listed local entries by hand after verifying hosted MCP."
			p.next = nil
		}

		return
	}
	if remove {
		p.Action, p.Detail = "conflict", "Configure hosted MCP first with fly mcp migrate."
		return
	}

	p.Action = "add"
	var status string
	if c.format == formatTOML {
		p.next, status, err = mergeCodexBytes(p.target.data, false)
	} else {
		data := p.target.data
		if len(bytes.TrimSpace(bytes.TrimPrefix(data, utf8BOM))) == 0 {
			data = []byte("{}")
		}
		p.next, status, err = mergeJSONBytes(data, c, false)
	}
	if err != nil || status != statusConfigured {
		p.Action, p.Detail = "error", "Cannot safely add the hosted entry."
		p.next = nil
	}
}

// Apply rechecks both files after confirmation, under the same writer lock
// as setup agent. A new invocation always builds a new preview.
func (p *MCPMigration) Apply(ctx context.Context) error {
	if len(p.next) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	dir, err := helpers.GetConfigDirectory()
	if err != nil {
		return err
	}
	if dir == "" {
		return errors.New("set FLY_CONFIG_DIR to a nonempty directory before migrating")
	}
	edit, other := p.target, p.source
	if p.Action == "remove" {
		edit, other = other, edit
	}
	out := withFileLocks(p.home, edit.path, other.path, func(wt writeTarget) mcpOutcome {
		fail := func(err error) mcpOutcome { return mcpOutcome{Err: err} }
		changed := errors.New("config changed since preview, rerun fly mcp migrate")
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		if other.path != edit.path && !other.unchanged(p.home) {
			return fail(changed)
		}
		if wt.target != edit.resolved {
			return fail(changed)
		}
		name := filepath.Base(wt.target)
		info, err := wt.dir.Lstat(name)
		if edit.data == nil {
			if !errors.Is(err, os.ErrNotExist) {
				return fail(changed)
			}
		} else {
			if err != nil || !info.Mode().IsRegular() {
				return fail(changed)
			}
			data, err := wt.dir.ReadFile(name)
			if err != nil || !bytes.Equal(data, edit.data) {
				return fail(changed)
			}
			p.Backup, err = backupMCPConfig(dir, data)
			if err != nil {
				return fail(err)
			}
		}
		check := func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			// Editors do not share flyctl's lock. Check again just before
			// publishing, including edits made while syncing the backup.
			if !edit.unchanged(p.home) || other.path != edit.path && !other.unchanged(p.home) {
				return changed
			}

			return nil
		}

		return mcpOutcome{Err: writeConfigChecked(wt, p.next, check)}
	})

	return out.Err
}

func backupMCPConfig(dir string, data []byte) (string, error) {
	f, err := os.CreateTemp(dir, "mcp-*.bak")
	if err != nil {
		return "", err
	}
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(f.Name())

		return "", err
	}

	return f.Name(), nil
}
