package machine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

const metadataAboutPlatformKeys = `Keys that start with ` + "`fly_`" + ` or ` + "`fly-`" + ` are managed by Fly.io: flyctl and the
platform set them on create, deploy and scale, and read them back to decide
which process group a Machine belongs to, which release it runs and whether
` + "`fly deploy`" + ` manages it (for example ` + "`fly_process_group`" + `, ` + "`fly_release_version`" + `
and ` + "`fly_platform_version`" + `). Changing them by hand can make deploys skip,
replace or destroy the Machine, so the command asks first; without a
terminal, pass ` + "`--yes`" + ` to change them.`

const metadataAboutRoutes = `The change applies at once, in any Machine state, without restarting the
Machine or adding a config version: it edits the current version. The
Machines API doesn't take a lease for it, so it goes through even while a
deploy holds one.`

func newMetadata() *cobra.Command {
	const (
		short = "Manage a Fly Machine's metadata"
		long  = `Read, set and remove the metadata of a Fly Machine: string key-value pairs
stored with its config, which you can read from inside the Machine and filter
Machines by. Unlike ` + "`fly machine update --metadata`" + `, these commands change
single keys without updating the rest of the Machine.

` + metadataAboutPlatformKeys
		usage = "metadata <command>"
	)

	cmd := command.New(usage, short, long, nil)

	cmd.Aliases = []string{"meta"}

	cmd.Args = cobra.NoArgs

	cmd.AddCommand(
		newMetadataList(),
		newMetadataSet(),
		newMetadataUnset(),
	)

	return cmd
}

func newMetadataList() *cobra.Command {
	const (
		short = "List a Fly Machine's metadata"
		long  = `List the metadata keys and values of a Fly Machine, sorted by key, in any
state. With ` + "`--json`" + `, print them as one JSON object.

Pass a machine ID; the app is looked up from it unless ` + "`--app`" + `, ` + "`FLY_APP`" + ` or
` + "`fly.toml`" + ` sets it. With no ID, you pick a machine of the app from a list in
a terminal; without a terminal, the ID is required.`
		usage = "list [machine-id]"
	)

	cmd := command.New(usage, short, long, runMetadataList,
		command.RequireSession,
		command.LoadAppNameIfPresent,
	)

	cmd.Aliases = []string{"ls"}
	cmd.Args = cobra.RangeArgs(0, 1)
	cmd.Example = `  fly machine metadata list 148e272a432968
  fly machine metadata list 148e272a432968 --json`

	flag.Add(
		cmd,
		flag.App(),
		flag.AppConfig(),
		selectFlag,
		flag.JSONOutput(),
	)

	return cmd
}

func newMetadataSet() *cobra.Command {
	const (
		short = "Set metadata keys on a Fly Machine"
		long  = `Set one or more metadata keys on a Fly Machine, given as KEY=VALUE pairs.
Other keys are left alone. Values can't be empty; remove a key with
` + "`fly machine metadata unset`" + `. Keys that already have the value are skipped.
Each key is set with its own request, so if one fails, the keys before it
stay set.

` + metadataAboutRoutes + `

` + metadataAboutPlatformKeys + `

Pass the machine ID before the pairs; the app is looked up from it unless
` + "`--app`" + `, ` + "`FLY_APP`" + ` or ` + "`fly.toml`" + ` sets it. With no ID, you pick a machine
of the app from a list in a terminal; without a terminal, the ID is required.
With ` + "`--json`" + `, print the keys set and skipped and the resulting metadata.`
		usage = "set [machine-id] KEY=VALUE..."
	)

	cmd := command.New(usage, short, long, runMetadataSet,
		command.RequireSession,
		command.LoadAppNameIfPresent,
	)

	cmd.Args = cobra.MinimumNArgs(1)
	cmd.Example = `  fly machine metadata set 148e272a432968 team=payments tier=gold
  fly machine metadata set -a my-app 148e272a432968 fly_process_group=worker --yes --json`

	flag.Add(
		cmd,
		flag.App(),
		flag.AppConfig(),
		selectFlag,
		flag.Yes(),
		flag.JSONOutput(),
	)

	return cmd
}

func newMetadataUnset() *cobra.Command {
	const (
		short = "Remove metadata keys from a Fly Machine"
		long  = `Remove one or more metadata keys from a Fly Machine. Keys that aren't set
are skipped. Each key is removed with its own request, so if one fails, the
keys before it stay removed.

` + metadataAboutRoutes + `

` + metadataAboutPlatformKeys + `

The machine ID comes first and is required, since it can't be told apart
from a key; the app is looked up from it unless ` + "`--app`" + `, ` + "`FLY_APP`" + ` or
` + "`fly.toml`" + ` sets it. With ` + "`--json`" + `, print the keys removed and skipped and
the resulting metadata.`
		usage = "unset <machine-id> KEY..."
	)

	cmd := command.New(usage, short, long, runMetadataUnset,
		command.RequireSession,
		command.LoadAppNameIfPresent,
	)

	cmd.Args = cobra.MinimumNArgs(2)
	cmd.Example = `  fly machine metadata unset 148e272a432968 team tier
  fly machine metadata unset 148e272a432968 fly_bluegreen_deployment_tag --yes --json`

	flag.Add(
		cmd,
		flag.App(),
		flag.AppConfig(),
		flag.Yes(),
		flag.JSONOutput(),
	)

	return cmd
}

// isPlatformMetadataKey reports whether key belongs to the fly_ and fly-
// namespaces that flyctl and the platform write and rely on, such as
// fly_process_group and fly-managed-postgres.
func isPlatformMetadataKey(key string) bool {
	key = strings.ToLower(key)

	return strings.HasPrefix(key, "fly_") || strings.HasPrefix(key, "fly-")
}

// confirmPlatformKeysPrompt asks the confirmation question; tests replace it.
var confirmPlatformKeysPrompt = prompt.Confirm

// confirmPlatformKeys asks before changing platform-managed keys, unless
// --yes is set. Without a terminal it fails and names --yes.
func confirmPlatformKeys(ctx context.Context, verb, machineID string, keys []string) error {
	var platform []string
	for _, k := range keys {
		if isPlatformMetadataKey(k) {
			platform = append(platform, k)
		}
	}
	if len(platform) == 0 || flag.GetYes(ctx) {
		return nil
	}

	list := strings.Join(platform, ", ")
	question := fmt.Sprintf("%s %s on machine %s? Fly.io manages these keys, and changing them can make deploys skip, replace or destroy the machine", verb, list, machineID)
	ok, err := confirmPlatformKeysPrompt(ctx, question)
	switch {
	case prompt.IsNonInteractive(err):
		is, it := "is", "it"
		if len(platform) > 1 {
			is, it = "are", "them"
		}

		return prompt.NonInteractiveError(fmt.Sprintf("%s %s managed by Fly.io: pass --yes to %s %s when not running interactively", list, is, strings.ToLower(verb), it))
	case err != nil:
		return err
	case !ok:
		return flyerr.Expected(errors.New("cancelled: no metadata changed"))
	}

	return nil
}

func runMetadataList(ctx context.Context) error {
	var (
		io  = iostreams.FromContext(ctx)
		cfg = config.FromContext(ctx)
	)

	machine, ctx, err := selectOneMachine(ctx, "", flag.FirstArg(ctx), len(flag.Args(ctx)) > 0)
	if err != nil {
		return err
	}
	appName := appconfig.NameFromContext(ctx)

	metadata, err := getMetadata(ctx, appName, machine.ID)
	if err != nil {
		return err
	}

	if cfg.JSONOutput {
		return render.JSON(io.Out, metadata)
	}

	if len(metadata) == 0 {
		fmt.Fprintf(io.Out, "Machine %s has no metadata\n", machine.ID)

		return nil
	}

	keys := sortedKeys(metadata)
	rows := make([][]string, 0, len(keys))
	for _, k := range keys {
		rows = append(rows, []string{k, metadata[k]})
	}

	return render.Table(io.Out, "", rows, "Key", "Value")
}

func getMetadata(ctx context.Context, appName, machineID string) (map[string]string, error) {
	metadata, err := flapsutil.ClientFromContext(ctx).GetMetadata(ctx, appName, machineID)
	if err != nil {
		return nil, accessError(err, appName, "read Machine metadata", readTokenHint)
	}
	if metadata == nil {
		metadata = map[string]string{}
	}

	return metadata, nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	return keys
}

// metadataSetResult is the --json result of set: the keys it set, the keys
// that already had the value, and the metadata afterwards.
type metadataSetResult struct {
	MachineID string            `json:"machine_id"`
	Set       []string          `json:"set"`
	Skipped   []string          `json:"skipped"`
	Metadata  map[string]string `json:"metadata"`
}

// metadataUnsetResult is the --json result of unset: the keys it removed,
// the keys that weren't set, and the metadata afterwards.
type metadataUnsetResult struct {
	MachineID string            `json:"machine_id"`
	Removed   []string          `json:"removed"`
	Skipped   []string          `json:"skipped"`
	Metadata  map[string]string `json:"metadata"`
}

type metadataPair struct{ key, value string }

// parseMetadataArgs splits set's arguments into an optional machine ID, which
// must come first and has no "=", and KEY=VALUE pairs.
func parseMetadataArgs(args []string) (machineID string, pairs []metadataPair, err error) {
	if len(args) > 0 && !strings.Contains(args[0], "=") {
		machineID, args = args[0], args[1:]
	}
	if len(args) == 0 {
		return "", nil, errors.New("no KEY=VALUE pairs given")
	}

	seen := map[string]int{}
	for _, arg := range args {
		key, value, ok := strings.Cut(arg, "=")
		key = strings.TrimSpace(key)
		switch {
		case !ok:
			return "", nil, fmt.Errorf("%q isn't a KEY=VALUE pair; the machine ID must come first", arg)
		case key == "":
			return "", nil, fmt.Errorf("%q has no key", arg)
		case strings.TrimSpace(value) == "":
			return "", nil, fmt.Errorf("%q has an empty value: remove a key with `fly machine metadata unset`", arg)
		}
		// A later value for the same key wins, as with --metadata.
		if i, dup := seen[key]; dup {
			pairs[i].value = value

			continue
		}
		seen[key] = len(pairs)
		pairs = append(pairs, metadataPair{key, value})
	}

	return machineID, pairs, nil
}

func runMetadataSet(ctx context.Context) error {
	var (
		io  = iostreams.FromContext(ctx)
		cfg = config.FromContext(ctx)
	)

	machineID, pairs, err := parseMetadataArgs(flag.Args(ctx))
	if err != nil {
		return err
	}

	machine, ctx, err := selectOneMachine(ctx, "", machineID, machineID != "")
	if err != nil {
		if machineID != "" && command.IsLookupNotFound(err) {
			// The first argument may be a pair typed without "=".
			return fmt.Errorf("%w (the first argument, %q, is read as a machine ID; pass metadata as KEY=VALUE)", err, machineID)
		}

		return err
	}
	appName := appconfig.NameFromContext(ctx)

	current, err := getMetadata(ctx, appName, machine.ID)
	if err != nil {
		return err
	}

	result := metadataSetResult{MachineID: machine.ID, Set: []string{}, Skipped: []string{}}
	var todo []metadataPair
	for _, p := range pairs {
		if v, ok := current[p.key]; ok && v == p.value {
			result.Skipped = append(result.Skipped, p.key)
		} else {
			todo = append(todo, p)
		}
	}

	keys := make([]string, 0, len(todo))
	for _, p := range todo {
		keys = append(keys, p.key)
	}
	if err := confirmPlatformKeys(ctx, "Set", machine.ID, keys); err != nil {
		return err
	}

	flapsClient := flapsutil.ClientFromContext(ctx)
	for _, p := range todo {
		if err := flapsClient.SetMetadata(ctx, appName, machine.ID, p.key, p.value); err != nil {
			return partialMetadataError(accessError(err, appName, "change Machine metadata", writeTokenHint), result.Set, "set")
		}
		result.Set = append(result.Set, p.key)
		current[p.key] = p.value
		if !cfg.JSONOutput {
			fmt.Fprintf(io.Out, "Set %s on machine %s\n", p.key, machine.ID)
		}
	}
	result.Metadata = current

	if cfg.JSONOutput {
		return render.JSON(io.Out, result)
	}
	for _, k := range result.Skipped {
		fmt.Fprintf(io.Out, "%s already has that value on machine %s\n", k, machine.ID)
	}

	return nil
}

func runMetadataUnset(ctx context.Context) error {
	var (
		io   = iostreams.FromContext(ctx)
		cfg  = config.FromContext(ctx)
		args = flag.Args(ctx)
	)

	machine, ctx, err := selectOneMachine(ctx, "", args[0], true)
	if err != nil {
		return err
	}
	appName := appconfig.NameFromContext(ctx)

	current, err := getMetadata(ctx, appName, machine.ID)
	if err != nil {
		return err
	}

	result := metadataUnsetResult{MachineID: machine.ID, Removed: []string{}, Skipped: []string{}}
	var todo []string
	for _, k := range args[1:] {
		k = strings.TrimSpace(k)
		switch {
		case k == "":
			return errors.New("metadata keys can't be empty")
		case slices.Contains(todo, k) || slices.Contains(result.Skipped, k):
			continue
		case strings.Contains(k, "="):
			return fmt.Errorf("%q looks like KEY=VALUE: pass only the key to remove", k)
		}
		if _, ok := current[k]; ok {
			todo = append(todo, k)
		} else {
			result.Skipped = append(result.Skipped, k)
		}
	}

	if err := confirmPlatformKeys(ctx, "Remove", machine.ID, todo); err != nil {
		return err
	}

	flapsClient := flapsutil.ClientFromContext(ctx)
	for _, k := range todo {
		if err := flapsClient.DeleteMetadata(ctx, appName, machine.ID, k); err != nil {
			return partialMetadataError(accessError(err, appName, "change Machine metadata", writeTokenHint), result.Removed, "removed")
		}
		result.Removed = append(result.Removed, k)
		delete(current, k)
		if !cfg.JSONOutput {
			fmt.Fprintf(io.Out, "Removed %s from machine %s\n", k, machine.ID)
		}
	}
	result.Metadata = current

	if cfg.JSONOutput {
		return render.JSON(io.Out, result)
	}
	for _, k := range result.Skipped {
		fmt.Fprintf(io.Out, "%s isn't set on machine %s\n", k, machine.ID)
	}

	return nil
}

// partialMetadataError names the keys already changed when a later one fails.
func partialMetadataError(err error, done []string, verb string) error {
	if len(done) == 0 {
		return err
	}

	return fmt.Errorf("%w (already %s: %s)", err, verb, strings.Join(done, ", "))
}
