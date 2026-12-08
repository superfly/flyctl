package sprites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

func newNetworkPolicy() *cobra.Command {
	const (
		short = "Show or change a sprite's network policy"

		long = `Show, set and reset the rules that limit what a sprite can reach on the
network. With no rules, a sprite can reach the internet. With rules, only what
they allow resolves and connects.

A policy is a JSON object, {"rules": [...]}. Each rule is a domain rule
({"domain": "api.example.com", "action": "allow"}, optionally with "methods"
and "paths"), a preset ({"include": "package-registries"}), or an address
rule ({"address": "db.example.com", "protocol": "tcp", "port": 5432,
"action": "allow"}; public IPv4/CIDR ranges are also accepted, while private
and reserved IPv4 ranges are rejected).
`
	)

	cmd := command.New("network-policy", short, long, nil)

	cmd.AddCommand(
		newNetworkPolicyShow(),
		newNetworkPolicySet(),
		newNetworkPolicyReset(),
	)

	return cmd
}

func newNetworkPolicyShow() *cobra.Command {
	const (
		short = "Show a sprite's network policy"

		long = `Show the rules in a sprite's network policy as a table. --json prints the
policy as 'fly sprites network-policy set --file' reads it, so it can be
edited and set again.
`
	)

	cmd := newCommand("show [flags] [sprite-name]", short, long, runNetworkPolicyShow)
	setSpriteArgs(cmd, spriteArgsName)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = `  fly sprites network-policy show my-sprite
  fly sprites network-policy show --json > policy.json`

	flag.Add(cmd, flag.JSONOutput())

	return cmd
}

// networkPolicy is a sprite's network policy. Rules stay raw so that --json
// prints them as the API sent them.
type networkPolicy struct {
	Rules []json.RawMessage `json:"rules"`
}

// networkRule holds the fields of a rule that 'show' prints.
type networkRule struct {
	Action   string   `json:"action"`
	Domain   string   `json:"domain"`
	Address  string   `json:"address"`
	Include  string   `json:"include"`
	Methods  []string `json:"methods"`
	Paths    []string `json:"paths"`
	Protocol string   `json:"protocol"`
	Port     int      `json:"port"`
}

func runNetworkPolicyShow(ctx context.Context, s *session) error {
	ios := iostreams.FromContext(ctx)

	name, err := s.spriteName(ctx, flag.FirstArg(ctx))
	if err != nil {
		return err
	}

	var policy networkPolicy
	if err := s.getJSON(ctx, spritePath(name, "policy/network"), &policy); err != nil {
		return fmt.Errorf("failed to get the network policy of sprite %s: %w", name, err)
	}

	if policy.Rules == nil {
		policy.Rules = []json.RawMessage{}
	}

	if jsonOutput(ctx) {
		return writeJSON(ios.Out, policy)
	}

	if len(policy.Rules) == 0 {
		fmt.Fprintf(ios.Out, "Sprite %s has no network policy rules, so it can reach the internet.\n", name)

		return nil
	}

	rows := make([][]string, 0, len(policy.Rules))
	for i, raw := range policy.Rules {
		var rule networkRule
		if err := json.Unmarshal(raw, &rule); err != nil {
			return fmt.Errorf("failed to read rule %d of the network policy: %w", i, err)
		}

		rows = append(rows, []string{rule.Action, rule.match(), rule.details()})
	}

	return render.Table(ios.Out, "", rows, "Action", "Match", "Details")
}

// match says what a rule applies to.
func (r *networkRule) match() string {
	switch {
	case r.Domain != "":
		return r.Domain
	case r.Address != "":
		return r.Address
	case r.Include != "":
		return "preset " + r.Include
	default:
		return ""
	}
}

// details lists a rule's narrower conditions: methods, paths, protocol and
// port.
func (r *networkRule) details() string {
	var parts []string

	if len(r.Methods) > 0 {
		parts = append(parts, "methods "+strings.Join(r.Methods, ","))
	}

	if len(r.Paths) > 0 {
		parts = append(parts, "paths "+strings.Join(r.Paths, ","))
	}

	switch {
	case r.Protocol != "" && r.Port != 0:
		parts = append(parts, r.Protocol+"/"+strconv.Itoa(r.Port))
	case r.Protocol != "":
		parts = append(parts, r.Protocol)
	case r.Port != 0:
		parts = append(parts, "port "+strconv.Itoa(r.Port))
	}

	return strings.Join(parts, "; ")
}

func newNetworkPolicySet() *cobra.Command {
	const (
		short = "Replace a sprite's network policy"

		long = `Replace a sprite's network policy with the one in a JSON file, {"rules": [...]}.
Use --file - to read it from standard input.

Adding the first rules to a sprite restarts it from its files, ending its
sessions, and so does setting {"rules": []}, which removes them all; changing
one set of rules for another applies in place. When it would restart the
sprite, it asks for confirmation unless --yes is set. 'fly sprites
network-policy reset' also removes every rule, and asks first.
`
	)

	cmd := newCommand("set [flags] [sprite-name]", short, long, runNetworkPolicySet)
	setSpriteArgs(cmd, spriteArgsName)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = `  fly sprites network-policy set my-sprite --file policy.json
  echo '{"rules":[{"include":"package-registries"}]}' | fly sprites network-policy set --file -`

	flag.Add(cmd,
		flag.Yes(),
		flag.JSONOutput(),
		flag.String{
			Name:        "file",
			Shorthand:   "f",
			Description: `JSON file with the policy, {"rules": [...]}, or - for standard input`,
		},
	)

	return cmd
}

func runNetworkPolicySet(ctx context.Context, s *session) error {
	ios := iostreams.FromContext(ctx)
	colorize := ios.ColorScheme()

	path := flag.GetString(ctx, "file")
	if path == "" {
		return errors.New(`--file is required: a JSON file with the policy, {"rules": [...]}, or - for standard input`)
	}

	data, err := readPolicyFile(ios, path)
	if err != nil {
		return err
	}

	// Check the shape here, where the file can be named; the API checks the
	// rules themselves.
	var policy networkPolicy
	if err := json.Unmarshal(data, &policy); err != nil {
		return fmt.Errorf("failed to parse %s: %w", path, err)
	}

	var shape map[string]json.RawMessage
	if err := json.Unmarshal(data, &shape); err != nil || shape["rules"] == nil {
		return fmt.Errorf(`%s must hold a JSON object with "rules", such as {"rules": []}`, path)
	}

	// Setting a policy can restart the sprite, so, like reset, require it to
	// be named or set for the directory rather than picked from a list.
	name, err := s.namedSprite(ctx, flag.FirstArg(ctx))
	if err != nil {
		return err
	}

	if !flag.GetYes(ctx) {
		switch proceed, err := confirmPolicyRestart(ctx, s, name, len(policy.Rules)); {
		case err != nil:
			return err
		case !proceed:
			printCancelled(ctx)
			return nil
		}
	}

	// The API replies once the policy applies, after a restart if it takes
	// one, so this can outlast apiCall's wait.
	resp, err := s.apiStream(ctx, http.MethodPost, spritePath(name, "policy/network"), json.RawMessage(data))
	if err != nil {
		return fmt.Errorf("failed to set the network policy of sprite %s: %w", name, err)
	}
	defer resp.Body.Close() //nolint:errcheck

	// The API answers with the policy as stored, or, for some sprites, with
	// no content; then the policy sent is the one stored.
	var stored networkPolicy
	if err := json.NewDecoder(resp.Body).Decode(&stored); err == nil && stored.Rules != nil {
		policy = stored
	}

	if policy.Rules == nil {
		policy.Rules = []json.RawMessage{}
	}

	if jsonOutput(ctx) {
		return writeJSON(ios.Out, policy)
	}

	rules := "rules"
	if len(policy.Rules) == 1 {
		rules = "rule"
	}

	fmt.Fprintf(ios.Out, "%s Set the network policy of sprite %s: %d %s\n", colorize.SuccessIcon(), colorize.Bold(name), len(policy.Rules), rules)

	return nil
}

// confirmPolicyRestart asks before a policy change that restarts the sprite:
// adding the first rules, or removing them all. Changing one set of rules for
// another applies in place, so it doesn't ask. It reports whether to go on.
func confirmPolicyRestart(ctx context.Context, s *session, name string, newRules int) (bool, error) {
	var current networkPolicy
	if err := s.getJSON(ctx, spritePath(name, "policy/network"), &current); err != nil {
		return false, fmt.Errorf("failed to get the network policy of sprite %s: %w", name, err)
	}

	var msg string
	switch {
	case len(current.Rules) == 0 && newRules > 0:
		msg = fmt.Sprintf("Sprite %s has no network policy rules yet. Adding them restarts it from its files, ending its sessions and processes. Continue?", name)
	case len(current.Rules) > 0 && newRules == 0:
		msg = fmt.Sprintf("Remove every network policy rule from sprite %s? It can then reach the internet, and removing the rules restarts it, ending its sessions and processes.", name)
	default:
		return true, nil
	}

	return confirm(ctx, msg, "setting a network policy that restarts the sprite")
}

// readPolicyFile reads the policy file at path, or standard input for "-".
func readPolicyFile(ios *iostreams.IOStreams, path string) ([]byte, error) {
	var (
		data []byte
		err  error
	)

	if path == "-" {
		data, err = io.ReadAll(ios.In)
	} else {
		data, err = os.ReadFile(path)
	}

	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", path, err)
	}

	return data, nil
}

func newNetworkPolicyReset() *cobra.Command {
	const (
		short = "Remove a sprite's network policy"

		long = `Remove every rule from a sprite's network policy, so it can reach the
internet again. Removing the rules restarts the sprite from its files, ending
its sessions. It asks for confirmation unless --yes is set.
`
	)

	cmd := newCommand("reset [flags] [sprite-name]", short, long, runNetworkPolicyReset)
	setSpriteArgs(cmd, spriteArgsName)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = `  fly sprites network-policy reset my-sprite
  fly sprites network-policy reset --yes`

	flag.Add(cmd, flag.Yes(), flag.JSONOutput())

	return cmd
}

func runNetworkPolicyReset(ctx context.Context, s *session) error {
	ios := iostreams.FromContext(ctx)
	colorize := ios.ColorScheme()

	// Resetting restarts the sprite, so require it to be named or set for the
	// directory rather than picked from a list.
	name, err := s.namedSprite(ctx, flag.FirstArg(ctx))
	if err != nil {
		return err
	}

	if err := s.requireSprites2(ctx, name, "network-policy reset"); err != nil {
		return err
	}

	if !flag.GetYes(ctx) {
		msg := fmt.Sprintf("Remove the network policy of sprite %s? It can then reach the internet, and removing the rules restarts it, ending its sessions.", name)

		switch confirmed, err := confirm(ctx, msg, "resetting a network policy"); {
		case err != nil:
			return err
		case !confirmed:
			printCancelled(ctx)
			return nil
		}
	}

	resp, err := s.apiStream(ctx, http.MethodDelete, spritePath(name, "policy/network"), nil)
	if err != nil {
		return fmt.Errorf("failed to reset the network policy of sprite %s: %w", name, err)
	}
	defer resp.Body.Close() //nolint:errcheck

	if jsonOutput(ctx) {
		return writeJSON(ios.Out, struct {
			Sprite string `json:"sprite"`
			Reset  bool   `json:"reset"`
		}{name, true})
	}

	fmt.Fprintf(ios.Out, "%s Removed the network policy of sprite %s\n", colorize.SuccessIcon(), colorize.Bold(name))

	return nil
}
