package machine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/spf13/cobra"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/format"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

func newVersions() *cobra.Command {
	const (
		short = "List and compare a Fly Machine's config versions"
		long  = `List and compare the config versions of a Fly Machine. Each create or
update of a Machine stores its config as a new version, so you can see what
an earlier deploy or ` + "`fly machine update`" + ` set and what changed since.
Metadata changes made with ` + "`fly machine metadata`" + ` edit the current version
instead of adding one.

List versions with ` + "`fly machine versions list`" + `, print one with
` + "`fly machine versions show`" + ` and compare two with ` + "`fly machine versions diff`" + `.`
		usage = "versions <command>"
	)

	cmd := command.New(usage, short, long, nil)

	cmd.Aliases = []string{"version"}

	cmd.Args = cobra.NoArgs

	cmd.AddCommand(
		newVersionsList(),
		newVersionsShow(),
		newVersionsDiff(),
	)

	return cmd
}

func newVersionsList() *cobra.Command {
	const (
		short = "List a Fly Machine's config versions"
		long  = `List the config versions of a Fly Machine, newest first: each version's ID,
when it was created, its image and size, and which version is current. With
` + "`--json`" + `, print every version with its full config as a JSON array, newest
first; ` + "`created_at`" + ` comes from the version ID, which is a ULID.

Pass a machine ID; the app is looked up from it unless ` + "`--app`" + `, ` + "`FLY_APP`" + ` or
` + "`fly.toml`" + ` sets it. With no ID, you pick a machine of the app from a list in
a terminal; without a terminal, the ID is required. Works in any state.`
		usage = "list [machine-id]"
	)

	cmd := command.New(usage, short, long, runVersionsList,
		command.RequireSession,
		command.LoadAppNameIfPresent,
	)

	cmd.Aliases = []string{"ls"}
	cmd.Args = cobra.RangeArgs(0, 1)
	cmd.Example = `  fly machine versions list 148e272a432968
  fly machine versions list 148e272a432968 --json`

	flag.Add(
		cmd,
		flag.App(),
		flag.AppConfig(),
		selectFlag,
		flag.JSONOutput(),
	)

	return cmd
}

func newVersionsShow() *cobra.Command {
	const (
		short = "Show one config version of a Fly Machine"
		long  = `Print the config a Fly Machine had at one version, as indented JSON. Find
version IDs with ` + "`fly machine versions list`" + `. With ` + "`--json`" + `, print the
version's ID, creation time, whether it is current and its config as one
JSON object, in the shape of a ` + "`fly machine versions list --json`" + ` entry.

The app is looked up from the machine ID unless ` + "`--app`" + `, ` + "`FLY_APP`" + ` or
` + "`fly.toml`" + ` sets it.`
		usage = "show <machine-id> <version>"
	)

	cmd := command.New(usage, short, long, runVersionsShow,
		command.RequireSession,
		command.LoadAppNameIfPresent,
	)

	cmd.Args = cobra.ExactArgs(2)
	cmd.Example = `  fly machine versions show 148e272a432968 01JF2Q7X3V9ZK8B5N6M4C2D1E0
  fly machine versions show 148e272a432968 01JF2Q7X3V9ZK8B5N6M4C2D1E0 --json`

	flag.Add(
		cmd,
		flag.App(),
		flag.AppConfig(),
		flag.JSONOutput(),
	)

	return cmd
}

func newVersionsDiff() *cobra.Command {
	const (
		short = "Compare two config versions of a Fly Machine"
		long  = `Show the config fields that differ between two versions of a Fly Machine:
added (+), removed (-) and changed (~), each by its JSON path, such as
` + "`guest.memory_mb`" + ` or ` + "`services[0].internal_port`" + `. A key with a dot,
bracket or quote in it is quoted, as in ` + "`metadata[\"com.example.team\"]`" + `.
Without a second version, compare with the current one. Find version IDs with
` + "`fly machine versions list`" + `.

With ` + "`--json`" + `, print the changes as a JSON object whose ` + "`changes`" + ` array
holds each path with its old and new JSON value; a missing side is null.

The app is looked up from the machine ID unless ` + "`--app`" + `, ` + "`FLY_APP`" + ` or
` + "`fly.toml`" + ` sets it.`
		usage = "diff <machine-id> <from-version> [<to-version>]"
	)

	cmd := command.New(usage, short, long, runVersionsDiff,
		command.RequireSession,
		command.LoadAppNameIfPresent,
	)

	cmd.Args = cobra.RangeArgs(2, 3)
	cmd.Example = `  fly machine versions diff 148e272a432968 01JF2Q7X3V9ZK8B5N6M4C2D1E0
  fly machine versions diff 148e272a432968 01JF2Q7X3V9ZK8B5N6M4C2D1E0 01JF3A0B1C2D3E4F5G6H7J8K9M --json`

	flag.Add(
		cmd,
		flag.App(),
		flag.AppConfig(),
		flag.JSONOutput(),
	)

	return cmd
}

// versionEntry is one version as the versions commands print it in JSON.
type versionEntry struct {
	Version    string             `json:"version"`
	CreatedAt  *time.Time         `json:"created_at"`
	Current    bool               `json:"current"`
	UserConfig *fly.MachineConfig `json:"user_config"`
}

func newVersionEntry(version, current string, cfg *fly.MachineConfig) versionEntry {
	return versionEntry{
		Version:    version,
		CreatedAt:  versionTime(version),
		Current:    version == current,
		UserConfig: cfg,
	}
}

// versionTime reads the creation time from a version ID, a ULID, or returns
// nil if it isn't one.
func versionTime(version string) *time.Time {
	id, err := ulid.ParseStrict(version)
	if err != nil {
		return nil
	}
	t := ulid.Time(id.Time()).UTC()

	return &t
}

// normalizeVersion upper-cases a version ID. Version IDs are ULIDs, which
// read the same in either case, and the API and the current-version check
// use upper case. Anything else is left as typed for the error message.
func normalizeVersion(version string) string {
	if versionTime(version) == nil {
		return version
	}

	return strings.ToUpper(version)
}

func runVersionsList(ctx context.Context) error {
	var (
		io  = iostreams.FromContext(ctx)
		cfg = config.FromContext(ctx)
	)

	machine, ctx, err := selectOneMachine(ctx, "", flag.FirstArg(ctx), len(flag.Args(ctx)) > 0)
	if err != nil {
		return err
	}
	appName := appconfig.NameFromContext(ctx)

	versions, err := flapsutil.ListMachineVersions(ctx, flapsutil.ClientFromContext(ctx), appName, machine.ID)
	if err != nil {
		return accessError(fmt.Errorf("could not list versions of machine %s: %w", machine.ID, err),
			appName, "read Machine versions", readTokenHint)
	}

	entries := make([]versionEntry, 0, len(versions))
	for _, v := range versions {
		entries = append(entries, newVersionEntry(v.Version, machine.InstanceID, v.UserConfig))
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Version > entries[j].Version })

	if cfg.JSONOutput {
		return render.JSON(io.Out, entries)
	}

	if len(entries) == 0 {
		fmt.Fprintf(io.Out, "No versions found for machine %s\n", machine.ID)

		return nil
	}

	rows := make([][]string, 0, len(entries))
	for _, e := range entries {
		created := ""
		if e.CreatedAt != nil {
			created = format.RelativeTime(*e.CreatedAt)
		}
		image, size := "", ""
		if e.UserConfig != nil {
			image = e.UserConfig.Image
			if g := e.UserConfig.Guest; g != nil {
				size = fmt.Sprintf("%s:%dMB", g.ToSize(), g.MemoryMB)
			}
		}
		current := ""
		if e.Current {
			current = "yes"
		}
		rows = append(rows, []string{e.Version, created, current, size, image})
	}

	return render.Table(io.Out, "", rows, "Version", "Created", "Current", "Size", "Image")
}

// getVersion fetches one version of the machine.
func getVersion(ctx context.Context, appName string, machine *fly.Machine, version string) (versionEntry, error) {
	noVersion := func(err error) error {
		msg := fmt.Errorf("machine %s has no version %s", machine.ID, version)
		if err != nil {
			msg = fmt.Errorf("%w: %w", msg, err)
		}

		return flyerr.WithSuggestion(msg,
			fmt.Sprintf("List its versions with `fly machine versions list %s`.", machine.ID))
	}

	if versionTime(version) == nil {
		return versionEntry{}, noVersion(errors.New("version IDs are 26-character ULIDs"))
	}

	client := flapsutil.ClientFromContext(ctx)
	var out fly.Machine
	err := client.GetMachineVersion(ctx, appName, machine.ID, version, &out)
	switch {
	case isNotFound(err) && strings.Contains(err.Error(), "machine not found"):
		// The Machine itself is gone, for example destroyed since the lookup.
		return versionEntry{}, machineLookupError(ctx, appName, fmt.Errorf("could not get machine %s: %w", machine.ID, err))
	case isNotFound(err):
		return versionEntry{}, noVersion(nil)
	case err != nil && !flapsutil.IsAuthorizationError(err):
		// The API answers an unknown version with a server error rather
		// than a 404, so check the list before reporting that error.
		if versions, listErr := flapsutil.ListMachineVersions(ctx, client, appName, machine.ID); listErr == nil &&
			!slices.ContainsFunc(versions, func(v flapsutil.MachineVersion) bool { return v.Version == version }) {
			return versionEntry{}, noVersion(nil)
		}

		return versionEntry{}, fmt.Errorf("could not get version %s of machine %s: %w", version, machine.ID, err)
	case err != nil:
		return versionEntry{}, accessError(fmt.Errorf("could not get version %s of machine %s: %w", version, machine.ID, err),
			appName, "read Machine versions", readTokenHint)
	}

	cfg := out.GetConfig()
	if cfg == nil {
		return versionEntry{}, fmt.Errorf("the Machines API returned no config for version %s of machine %s", version, machine.ID)
	}

	return newVersionEntry(version, machine.InstanceID, cfg), nil
}

func runVersionsShow(ctx context.Context) error {
	var (
		io   = iostreams.FromContext(ctx)
		cfg  = config.FromContext(ctx)
		args = flag.Args(ctx)
	)

	machine, ctx, err := selectOneMachine(ctx, "", args[0], true)
	if err != nil {
		return err
	}

	entry, err := getVersion(ctx, appconfig.NameFromContext(ctx), machine, normalizeVersion(args[1]))
	if err != nil {
		return err
	}

	if cfg.JSONOutput {
		return render.JSON(io.Out, entry)
	}

	header := "Version " + entry.Version + " of machine " + machine.ID
	var notes []string
	if entry.CreatedAt != nil {
		notes = append(notes, "created "+entry.CreatedAt.Format(time.RFC3339))
	}
	if entry.Current {
		notes = append(notes, "current")
	}
	if len(notes) > 0 {
		header += " (" + strings.Join(notes, ", ") + ")"
	}
	fmt.Fprintln(io.Out, header)

	b, err := json.MarshalIndent(entry.UserConfig, "", "  ")
	if err != nil {
		return err
	}
	fmt.Fprintln(io.Out, string(b))

	return nil
}

// configChange is one field that differs between two versions. A nil side
// means the field isn't set in that version.
type configChange struct {
	Path string          `json:"path"`
	From json.RawMessage `json:"from"`
	To   json.RawMessage `json:"to"`
}

type versionsDiff struct {
	MachineID string         `json:"machine_id"`
	From      string         `json:"from"`
	To        string         `json:"to"`
	Changes   []configChange `json:"changes"`
}

func runVersionsDiff(ctx context.Context) error {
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

	fromVersion, toVersion := normalizeVersion(args[1]), machine.InstanceID
	if len(args) > 2 {
		toVersion = normalizeVersion(args[2])
	}
	if toVersion == "" {
		return fmt.Errorf("machine %s reports no current version: pass the version to compare with", machine.ID)
	}

	from, err := getVersion(ctx, appName, machine, fromVersion)
	if err != nil {
		return err
	}
	to, err := getVersion(ctx, appName, machine, toVersion)
	if err != nil {
		return err
	}

	changes, err := diffConfigs(from.UserConfig, to.UserConfig)
	if err != nil {
		return err
	}

	if cfg.JSONOutput {
		return render.JSON(io.Out, versionsDiff{MachineID: machine.ID, From: fromVersion, To: toVersion, Changes: changes})
	}

	if len(changes) == 0 {
		fmt.Fprintf(io.Out, "Versions %s and %s of machine %s have the same config\n", fromVersion, toVersion, machine.ID)

		return nil
	}

	colorize := io.ColorScheme()
	fmt.Fprintf(io.Out, "Changes from %s to %s on machine %s:\n", fromVersion, toVersion, machine.ID)
	for _, c := range changes {
		switch {
		case c.From == nil:
			fmt.Fprintln(io.Out, colorize.Green(fmt.Sprintf("+ %s: %s", c.Path, c.To)))
		case c.To == nil:
			fmt.Fprintln(io.Out, colorize.Red(fmt.Sprintf("- %s: %s", c.Path, c.From)))
		default:
			fmt.Fprintln(io.Out, colorize.Yellow(fmt.Sprintf("~ %s: %s -> %s", c.Path, c.From, c.To)))
		}
	}

	return nil
}

// diffConfigs compares two configs field by field, through their JSON form,
// and returns the leaf paths that differ, sorted by path.
func diffConfigs(from, to *fly.MachineConfig) ([]configChange, error) {
	a, err := flattenJSON(from)
	if err != nil {
		return nil, err
	}
	b, err := flattenJSON(to)
	if err != nil {
		return nil, err
	}

	paths := make([]string, 0, len(a)+len(b))
	for p := range a {
		paths = append(paths, p)
	}
	for p := range b {
		if _, ok := a[p]; !ok {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)

	changes := []configChange{}
	for _, p := range paths {
		va, inA := a[p]
		vb, inB := b[p]
		if inA && inB && bytes.Equal(va, vb) {
			continue
		}
		c := configChange{Path: p}
		if inA {
			c.From = va
		}
		if inB {
			c.To = vb
		}
		changes = append(changes, c)
	}

	return changes, nil
}

// flattenJSON maps each leaf of v's JSON form to its compact JSON value, keyed
// by a path such as services[0].ports[1].port. Nulls, empty objects and empty
// arrays count as unset: several config fields are written that way when
// they have no value, so leaving them out keeps them out of the diff.
func flattenJSON(v any) (map[string]json.RawMessage, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var tree any
	if err := json.Unmarshal(raw, &tree); err != nil {
		return nil, err
	}

	out := map[string]json.RawMessage{}
	var walk func(path string, node any) error
	walk = func(path string, node any) error {
		switch n := node.(type) {
		case nil:
			return nil
		case map[string]any:
			for k, child := range n {
				if err := walk(joinPath(path, k), child); err != nil {
					return err
				}
			}

			return nil
		case []any:
			for i, child := range n {
				if err := walk(path+"["+strconv.Itoa(i)+"]", child); err != nil {
					return err
				}
			}

			return nil
		}
		b, err := json.Marshal(node)
		if err != nil {
			return err
		}
		out[path] = b

		return nil
	}

	return out, walk("", tree)
}

// joinPath appends key to parent as .key, or as ["key"] when the key is
// empty or holds a character that would make the path ambiguous.
func joinPath(parent, key string) string {
	if key == "" || strings.ContainsAny(key, `.[]"`) {
		return parent + "[" + strconv.Quote(key) + "]"
	}
	if parent == "" {
		return key
	}

	return parent + "." + key
}
