package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/setup"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/iostreams"
)

func newMigrate() *cobra.Command {
	cmd := command.New("migrate", "Move local flyctl MCP connections to hosted Fly MCP", `Find local fly mcp server entries and add https://mcp.fly.io as "fly".
Review the files before confirming. Existing files are backed up in the
flyctl config directory. Keep backups private as they can contain secrets.

Restart the client, authorize Fly in your browser and verify the hosted
tools. The old access flags do not carry over. Only then run with
--agent <client> --remove-local to remove the listed local entries. This confirms that
you tested the hosted connection. Proxies are never removed.

Use --agent to limit discovery to one client. For an agent with no local
entry, use fly setup agent --skip-skills. For other config files, add
https://mcp.fly.io manually using Streamable HTTP and OAuth.
--dry-run and --json without --yes preview changes only.`, runMigrate)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly mcp migrate --dry-run
  fly mcp migrate --agent cursor
  fly mcp migrate --agent cursor --remove-local`
	flag.Add(cmd, flag.Yes(), flag.JSONOutput(),
		flag.String{Name: "agent", Description: "Only check this client (claude-code, cursor, codex, copilot, factory-droid, antigravity, opencode, claude, vscode, zed, windsurf, neovim)"},
		flag.Bool{Name: "dry-run", Description: "Preview changes without editing client files"},
		flag.Bool{Name: "remove-local", Description: "Confirm hosted MCP works and remove only the listed local entries"},
	)

	return cmd
}

const migrateHint = "Restart the client, authorize https://mcp.fly.io and check access with get_fly_context. The old access flags do not carry over."

func runMigrate(ctx context.Context) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}

	return migrateClients(ctx, home)
}

func migrateClients(ctx context.Context, home string) error {
	agent := flag.GetString(ctx, "agent")
	var legacy []setup.LegacyMCPConfig
	for _, client := range legacyConfigPaths(home) {
		if agent != "" && agent != client.ToolName {
			continue
		}
		for _, c := range client.sources(home) {
			legacy = append(legacy, setup.LegacyMCPConfig{Client: c.ToolName, Path: c.Path, Container: c.ConfigName})
		}
	}
	remove := flag.GetBool(ctx, "remove-local")
	if remove && agent == "" {
		return errors.New("use --agent to select the client where you verified hosted MCP")
	}
	plans, err := setup.PlanMCPMigration(home, legacy, agent, remove)
	if err != nil {
		return err
	}
	streams := iostreams.FromContext(ctx)
	asJSON, yes := flag.GetBool(ctx, "json"), flag.GetYes(ctx)
	preview := flag.GetBool(ctx, "dry-run") || asJSON && !yes
	var edits, failed, hosted bool
	for _, p := range plans {
		edits = edits || p.Action == "add" || p.Action == "remove"
		failed = failed || p.Action == "error" || p.Action == "conflict"
		hosted = hosted || p.Action == "configured"
	}
	if !asJSON {
		printMigration(streams.Out, plans)
	}
	if edits && !preview && !yes {
		question := "Back up existing files and add hosted Fly MCP?"
		if remove {
			question = "Have you verified hosted MCP in each listed client and want to back up and remove these local entries?"
		}
		ok, err := prompt.Confirm(ctx, question)
		if prompt.IsNonInteractive(err) {
			return prompt.NonInteractiveError("use --dry-run to preview or --yes to apply the listed changes")
		}
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("migration cancelled")
		}
	}
	if !preview {
		for i := range plans {
			p := &plans[i]
			if p.Action != "add" && p.Action != "remove" {
				continue
			}
			err := p.Apply(ctx)
			if err != nil {
				failed = true
				p.Action, p.Detail = "error", err.Error()
				if !asJSON {
					fmt.Fprintf(streams.ErrOut, "%s: %s\n", p.Client, p.Detail)
				}
			} else if p.Action == "add" {
				p.Action = "added"
				hosted = true
			} else {
				p.Action = "removed"
			}
			if !asJSON && p.Backup != "" {
				fmt.Fprintf(streams.Out, "%s backup saved to %q\n", p.Client, p.Backup)
			}
		}
	}
	if asJSON {
		if err := json.NewEncoder(streams.Out).Encode(plans); err != nil {
			return err
		}
	} else if !remove && hosted && !preview {
		fmt.Fprintln(streams.Out, migrateHint)
		for i, p := range plans {
			if (p.Action == "added" || p.Action == "configured") && (i == 0 || plans[i-1].Client != p.Client) {
				fmt.Fprintf(streams.Out, "After verifying %s, run fly mcp migrate --agent %s --remove-local\n", p.Client, p.Client)
			}
		}
	}
	if failed {
		return errors.New("some MCP configurations need attention")
	}

	return nil
}

func printMigration(out io.Writer, plans []setup.MCPMigration) {
	if len(plans) == 0 {
		fmt.Fprintln(out, "No local fly mcp server entries found. For new connections run fly setup agent --skip-skills.")
		return
	}
	for _, p := range plans {
		fmt.Fprintf(out, "%s %q", p.Client, p.Source)
		if len(p.Entries) > 0 {
			fmt.Fprintf(out, " %q", p.Entries)
		}
		fmt.Fprintln(out)
		switch p.Action {
		case "add":
			fmt.Fprintf(out, "  Add fly (https://mcp.fly.io) to %q and keep the local entries.\n", p.Target)
		case "remove":
			fmt.Fprintf(out, "  Remove the listed local entries. Keep hosted fly in %q.\n", p.Target)
		case "shared":
			fmt.Fprintf(out, "  Uses the same hosted entry in %q.\n", p.Target)
		case "configured":
			fmt.Fprintf(out, "  Hosted fly is configured in %q.\n", p.Target)
		}
		if len(p.Manual) > 0 {
			fmt.Fprintf(out, "  Manual review only %q\n", p.Manual)
		}
		if p.Detail != "" {
			fmt.Fprintf(out, "  %s\n", p.Detail)
		}
	}
}
