package sprites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"
	sprites "github.com/superfly/sprites-go"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/iostreams"
)

// spriteNameRegex matches the names the Sprites API accepts.
var spriteNameRegex = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

func validateSpriteName(name string) error {
	switch {
	case len(name) < 3:
		return errors.New("sprite name must be at least 3 characters")
	case len(name) > 55:
		return errors.New("sprite name must be at most 55 characters")
	case !spriteNameRegex.MatchString(name):
		return errors.New("sprite name must contain only lowercase letters, numbers, and hyphens, and start and end with a letter or number")
	}

	return nil
}

func newCreate() *cobra.Command {
	const (
		short = "Create a new sprite"

		long = `Create a new sprite in the selected organization.

A sprite runs a base Ubuntu image with a writable overlay that holds your
changes. It pauses when idle and resumes on demand.

After creating the sprite, this command opens a console in it unless
--skip-console or --json is passed or the command is not running in a terminal.
`
	)

	cmd := newCommand("create [flags] [sprite-name]", short, long, runCreate)
	setSpriteArgs(cmd, spriteArgsNew)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = `  fly sprites create my-sprite
  fly sprites create -o my-org dev-sprite --label env:dev
  fly sprites create my-sprite --skip-console
  fly sprites create my-sprite --max-cpus 4 --max-ram-gb 8 --idle-timeout 10m`

	flag.Add(cmd,
		flag.JSONOutput(),
		flag.Bool{
			Name:        "skip-console",
			Description: "Exit after creating the sprite instead of opening a console",
		},
		flag.StringArray{
			Name:        "label",
			Description: "Label to apply to the sprite (can be repeated)",
		},
	)
	flag.Add(cmd, resourceFlags(true)...)

	return cmd
}

func runCreate(ctx context.Context, s *session) error {
	io := iostreams.FromContext(ctx)
	colorize := io.ColorScheme()

	name, err := argOrFlagSprite(ctx, flag.FirstArg(ctx))
	if err != nil {
		return err
	}

	if name == "" {
		if err := prompt.String(ctx, &name, "Sprite name:", "", true); err != nil {
			if prompt.IsNonInteractive(err) {
				return errors.New("a sprite name is required when not running interactively")
			}

			return err
		}
	}

	if err := validateSpriteName(name); err != nil {
		return err
	}

	config, err := resourceConfig(ctx)
	if err != nil {
		return err
	}

	secrets, err := parseSecrets(flag.GetStringArray(ctx, "secret"))
	if err != nil {
		return err
	}

	labels := flag.GetStringArray(ctx, "label")

	// With --json, progress goes to stderr and the result to stdout.
	jsonOut := flag.GetBool(ctx, "json")
	progress := io.Out
	if jsonOut {
		progress = io.ErrOut
	}

	fmt.Fprintf(progress, "Creating sprite %s in organization %s...\n", colorize.Bold(name), s.orgDisplay())

	start := time.Now()

	var sprite *sprites.Sprite
	if body := createRequest(name, labels, config, secrets); body != nil {
		// createSprite says itself what failed: the sprite may exist.
		if sprite, err = createSprite(ctx, s, body); err != nil {
			return err
		}
	} else if sprite, err = s.Client.CreateSpriteWithOrg(ctx, name, nil, nil, labels); err != nil {
		return fmt.Errorf("failed to create sprite: %w", err)
	}

	if jsonOut {
		// The create call returns only the name, so look up the rest.
		if created, err := s.Client.GetSprite(ctx, sprite.Name()); err == nil {
			sprite = created
		}

		return writeJSON(io.Out, spriteToJSON(sprite))
	}

	fmt.Fprintf(io.Out, "%s Created sprite %s in %.1fs\n",
		colorize.SuccessIcon(), colorize.Bold(sprite.Name()), time.Since(start).Seconds())

	// The create call returns only the name. The URL is worth a lookup, but
	// not worth failing over.
	if created, err := s.Client.GetSprite(ctx, sprite.Name()); err == nil && created.URL != "" {
		fmt.Fprintf(io.Out, "  URL: %s\n", created.URL)
	}

	if flag.GetBool(ctx, "skip-console") || !io.IsInteractive() {
		return nil
	}

	fmt.Fprintln(io.Out, "Connecting to console...")

	return openConsole(ctx, sprite, true)
}

func newDestroy() *cobra.Command {
	const (
		short = "Destroy a sprite"

		long = `Permanently destroy a sprite and all of its data, including its checkpoints.
This cannot be undone.
`
	)

	cmd := newCommand("destroy [flags] [sprite-name]", short, long, runDestroy)
	setSpriteArgs(cmd, spriteArgsName)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Aliases = []string{"delete", "rm"}

	flag.Add(cmd,
		flag.Yes(),
		flag.JSONOutput(),
		// --force comes from the standalone sprite CLI, so it still works, but
		// it's hidden: on fly machine destroy, --force kills a running
		// Machine rather than skipping the prompt.
		flag.Bool{
			Name:        "force",
			Description: "Skip the confirmation prompt (same as --yes)",
			Hidden:      true,
		},
	)

	return cmd
}

func runDestroy(ctx context.Context, s *session) error {
	io := iostreams.FromContext(ctx)
	colorize := io.ColorScheme()

	// Destroying is irreversible, so require the sprite to be named or set for
	// the directory rather than picked from a list.
	name, err := s.namedSprite(ctx, flag.FirstArg(ctx))
	if err != nil {
		return err
	}

	if !flag.GetYes(ctx) && !flag.GetBool(ctx, "force") {
		msg := fmt.Sprintf("Destroy sprite %s in organization %s? This permanently deletes the sprite and all its data.",
			name, s.orgDisplay())

		switch confirmed, err := confirm(ctx, msg, "destroying a sprite"); {
		case err != nil:
			return err
		case !confirmed:
			printCancelled(ctx)
			return nil
		}
	}

	if err := s.Client.DeleteSprite(ctx, name); err != nil {
		return fmt.Errorf("failed to destroy sprite: %w", err)
	}

	// Drop the directory's .sprite file if it pointed at this sprite.
	wd := state.WorkingDirectory(ctx)
	if sf, path, _ := readSpriteFile(wd); sf != nil && sf.Sprite == name && (sf.Organization == "" || sf.Organization == s.Org) {
		if path == spriteFileWritePath(wd) {
			if err := removeSpriteFile(wd); err != nil {
				fmt.Fprintf(io.ErrOut, "Warning: failed to remove %s: %v\n", path, err)
			}
		}
	}

	if flag.GetBool(ctx, "json") {
		return writeJSON(io.Out, struct {
			Sprite    string `json:"sprite"`
			Destroyed bool   `json:"destroyed"`
		}{name, true})
	}

	fmt.Fprintf(io.Out, "%s Sprite %s destroyed\n", colorize.SuccessIcon(), colorize.Bold(name))

	return nil
}

// printCancelled says a declined command did nothing: on stdout, unless
// --json reserves stdout for a result.
func printCancelled(ctx context.Context) {
	ios := iostreams.FromContext(ctx)

	out := ios.Out
	if flag.GetBool(ctx, "json") {
		out = ios.ErrOut
	}

	fmt.Fprintln(out, "Cancelled.")
}

// confirmPrompt asks a yes/no question. Tests replace it to answer.
var confirmPrompt = prompt.Confirm

// confirm asks the user to confirm an action. Not running interactively, it
// fails and points at --yes; what names the action for that error.
func confirm(ctx context.Context, msg, what string) (bool, error) {
	confirmed, err := confirmPrompt(ctx, msg)
	if prompt.IsNonInteractive(err) {
		return false, flyerr.WithSuggestion(
			fmt.Errorf("%s needs confirmation", what),
			"Pass --yes to confirm when not running interactively.",
		)
	}

	return confirmed, err
}

func newUse() *cobra.Command {
	const (
		short = "Set the sprite used in the current directory"

		long = `Write a .sprite file in the current directory that names a sprite and its
organization. Other sprites commands run in this directory, or below it, use
that sprite when --sprite is not passed.

The file is the same one the standalone sprite CLI reads and writes.
`
	)

	cmd := newCommand("use [flags] [sprite-name]", short, long, runUse)
	setSpriteArgs(cmd, spriteArgsName)
	cmd.Args = cobra.MaximumNArgs(1)

	flag.Add(cmd,
		flag.JSONOutput(),
		flag.Bool{
			Name:        "unset",
			Description: "Remove the .sprite file from the current directory",
		},
	)

	// --unset only touches a local file, so it must work logged out.
	run := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if unset, _ := cmd.Flags().GetBool("unset"); unset {
			return runUnset(cmd)
		}

		return run(cmd, args)
	}

	return cmd
}

func runUnset(cmd *cobra.Command) error {
	if err := removeSpriteFile("."); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return errors.New("no .sprite file found in the current directory")
		}

		return fmt.Errorf("failed to remove the .sprite file: %w", err)
	}

	if jsonOut, _ := cmd.Flags().GetBool("json"); jsonOut {
		return writeJSON(cmd.OutOrStdout(), struct {
			Removed bool `json:"removed"`
		}{true})
	}

	fmt.Fprintln(cmd.OutOrStdout(), "Removed the .sprite file from the current directory")

	return nil
}

func runUse(ctx context.Context, s *session) error {
	io := iostreams.FromContext(ctx)
	colorize := io.ColorScheme()

	name, err := argOrFlagSprite(ctx, flag.FirstArg(ctx))
	if err != nil {
		return err
	}

	org := s.Org
	picked := name == ""

	if picked {
		if name, err = s.selectSprite(ctx); err != nil {
			if prompt.IsNonInteractive(err) {
				return errors.New("a sprite name is required when not running interactively")
			}

			return err
		}
	}

	// A sprite picked from the list exists; its organization is only worth a
	// lookup when the session does not know it.
	if !picked || org == "" {
		info, err := s.Client.GetSprite(ctx, name)
		if err != nil {
			return fmt.Errorf("failed to find sprite %s in organization %s: %w", name, s.orgDisplay(), err)
		}

		// With SPRITE_TOKEN the session has no organization, but the .sprite
		// file needs one: without it, the file would match a same-named
		// sprite in whatever organization a later command uses.
		if org == "" {
			org = info.OrganizationName
		}
	}

	if err := writeSpriteFile(state.WorkingDirectory(ctx), org, name); err != nil {
		return fmt.Errorf("failed to write the .sprite file: %w", err)
	}

	if flag.GetBool(ctx, "json") {
		return writeJSON(io.Out, struct {
			Sprite       string `json:"sprite"`
			Organization string `json:"organization"`
		}{name, org})
	}

	orgDisplay := s.orgDisplay()
	if org != "" {
		orgDisplay = org
	}

	fmt.Fprintf(io.Out, "%s Now using sprite %s from organization %s\n",
		colorize.SuccessIcon(), colorize.Bold(name), orgDisplay)
	fmt.Fprintln(io.Out, "\nOther sprites commands in this directory will use this sprite by default.")
	fmt.Fprintln(io.Out, "To unset, run: fly sprites use --unset")

	return nil
}

func newInfo() *cobra.Command {
	const (
		short = "Show a sprite's details, including its URL and labels"

		long = `Show a sprite's details: its organization, ID, status, runtime version,
creation and last running times, URL, who may reach the URL, and labels.

For a Sprites 2 sprite it also shows what the sprite may call and be called
by: its services other sprites can reach, the service grants that let it call
other sprites' services and that let others call it, and the organization's
connectors with whether their access policies let the sprite use them.
None of this wakes the sprite.
`
	)

	cmd := newCommand("info [flags] [sprite-name]", short, long, runInfo)
	setSpriteArgs(cmd, spriteArgsName)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Aliases = []string{"status"}

	flag.Add(cmd, flag.JSONOutput())

	return cmd
}

func runInfo(ctx context.Context, s *session) error {
	io := iostreams.FromContext(ctx)

	name, err := s.spriteName(ctx, flag.FirstArg(ctx))
	if err != nil {
		return err
	}

	sprite, err := s.Client.GetSprite(ctx, name)
	if err != nil {
		return fmt.Errorf("failed to get sprite info: %w", err)
	}

	reach, warnings := readReach(ctx, s, sprite)
	for _, w := range warnings {
		fmt.Fprintf(io.ErrOut, "Warning: %v\n", w)
	}

	if flag.GetBool(ctx, "json") {
		out := infoJSON{spriteJSON: spriteToJSON(sprite)}
		if reach != nil {
			out.Discovery, out.ServiceGrants = reach.discovery, reach.grants

			if reach.connectors != nil {
				out.Connectors = &reach.connectors
			}
		}

		return writeJSON(io.Out, out)
	}

	field := func(label, value string) {
		if value != "" {
			fmt.Fprintf(io.Out, "%-16s %s\n", label+":", value)
		}
	}

	org := sprite.OrganizationName
	if org == "" {
		org = s.Org
	}

	field("Name", sprite.Name())
	field("Organization", org)
	field("ID", sprite.ID)
	field("Status", sprite.Status)
	field("Runtime version", s.Client.SpriteVersion())

	if !sprite.CreatedAt.IsZero() {
		field("Created", sprite.CreatedAt.Format(time.RFC3339))
	}

	if sprite.LastRunningAt != nil && !sprite.LastRunningAt.IsZero() {
		field("Last running", sprite.LastRunningAt.Format(time.RFC3339))
	}

	if sprite.URL == "" {
		fmt.Fprintf(io.Out, "No URL available for sprite %s\n", sprite.Name())
	} else {
		field("URL", sprite.URL)
		field("Auth", urlAuth(sprite))
	}

	field("Labels", strings.Join(sprite.Labels, ", "))

	if reach != nil {
		printReach(io.Out, reach)
	}

	return nil
}

// urlAuth returns who may reach the sprite's URL. "sprite", the default,
// restricts it to members of the organization.
func urlAuth(sprite *sprites.Sprite) string {
	if sprite.URLSettings != nil && sprite.URLSettings.Auth != "" {
		return sprite.URLSettings.Auth
	}

	return "sprite"
}

// urlPrivateAccess is who may reach the sprite's URL while it is private.
func urlPrivateAccess(sprite *sprites.Sprite) string {
	if sprite.URLSettings != nil && sprite.URLSettings.PrivateAccess != "" {
		return sprite.URLSettings.PrivateAccess
	}

	return "admins"
}

func newConfig() *cobra.Command {
	const (
		short = "Show or update a sprite's configuration"

		long = `Show a sprite's URL authentication, private access setting and labels.
Use 'fly sprites config update' to change them.
`
	)

	cmd := newCommand("config [flags] [sprite-name]", short, long, runConfigShow)
	setSpriteArgs(cmd, spriteArgsName)
	cmd.Args = cobra.MaximumNArgs(1)

	flag.Add(cmd, flag.JSONOutput())

	cmd.AddCommand(newConfigUpdate())

	return cmd
}

func runConfigShow(ctx context.Context, s *session) error {
	name, err := s.spriteName(ctx, flag.FirstArg(ctx))
	if err != nil {
		return err
	}

	sprite, err := s.Client.GetSprite(ctx, name)
	if err != nil {
		return fmt.Errorf("failed to get sprite config: %w", err)
	}

	return printConfig(ctx, sprite, nil)
}

// configJSON is a sprite's configuration as printed by --json. Resources
// holds the resource and idle settings after a 'config update' that changed
// them.
type configJSON struct {
	Sprite        string          `json:"sprite"`
	URLAuth       string          `json:"url_auth"`
	PrivateAccess string          `json:"private_access"`
	Labels        []string        `json:"labels"`
	Resources     json.RawMessage `json:"resources,omitempty"`
}

func printConfig(ctx context.Context, sprite *sprites.Sprite, resources json.RawMessage) error {
	io := iostreams.FromContext(ctx)

	privateAccess := urlPrivateAccess(sprite)

	if flag.GetBool(ctx, "json") {
		labels := sprite.Labels
		if labels == nil {
			labels = []string{}
		}

		return writeJSON(io.Out, configJSON{
			Sprite:        sprite.Name(),
			URLAuth:       urlAuth(sprite),
			PrivateAccess: privateAccess,
			Labels:        labels,
			Resources:     resources,
		})
	}

	labels := "(none)"
	if len(sprite.Labels) > 0 {
		labels = strings.Join(sprite.Labels, ", ")
	}

	fmt.Fprintf(io.Out, "url-auth:       %s\n", urlAuth(sprite))
	fmt.Fprintf(io.Out, "private-access: %s\n", privateAccess)
	fmt.Fprintf(io.Out, "labels:         %s\n", labels)

	return nil
}

func newConfigUpdate() *cobra.Command {
	const (
		short = "Update a sprite's configuration"

		long = `Update a sprite's URL authentication, private access setting, labels,
resources or idle policy.

--url-auth is "public" (no authentication) or "sprite" (organization members
only). --private-access applies to private URLs and is "admins" or "org_users".

CPU, memory and a larger disk take effect at the sprite's next cold start, as
do --idle-timeout and --auto-idle/--no-auto-idle. The disk cannot shrink.
`
	)

	cmd := newCommand("update [flags] [sprite-name]", short, long, runConfigUpdate)
	setSpriteArgs(cmd, spriteArgsName)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = `  fly sprites config update --url-auth public
  fly sprites config update my-sprite --label env:prod --label team:web
  fly sprites config update --clear-labels
  fly sprites config update my-sprite --max-ram-gb 16 --idle-timeout 30m`

	flag.Add(cmd,
		flag.JSONOutput(),
		flag.String{
			Name:        "url-auth",
			Description: `URL authentication: "public" or "sprite"`,
		},
		flag.String{
			Name:        "private-access",
			Description: `Who can reach a private sprite URL: "admins" or "org_users"`,
		},
		flag.StringArray{
			Name:        "label",
			Description: "Label to apply to the sprite (can be repeated)",
		},
		flag.Bool{
			Name:        "clear-labels",
			Description: "Clear all existing labels before applying --label",
		},
	)
	flag.Add(cmd, resourceFlags(false)...)

	return cmd
}

func runConfigUpdate(ctx context.Context, s *session) error {
	io := iostreams.FromContext(ctx)

	var (
		auth          = flag.GetString(ctx, "url-auth")
		privateAccess = flag.GetString(ctx, "private-access")
		labels        = flag.GetStringArray(ctx, "label")
		clearLabels   = flag.GetBool(ctx, "clear-labels")
	)

	config, err := resourceConfig(ctx)
	if err != nil {
		return err
	}

	settings := auth != "" || privateAccess != "" || len(labels) > 0 || clearLabels

	switch {
	case !settings && config == nil:
		return errors.New("at least one of --url-auth, --private-access, --label, --clear-labels, or a resource or idle flag is required")
	case auth != "" && auth != "public" && auth != "sprite":
		return fmt.Errorf(`invalid --url-auth %q: must be "public" or "sprite"`, auth)
	case privateAccess != "" && privateAccess != "admins" && privateAccess != "org_users":
		return fmt.Errorf(`invalid --private-access %q: must be "admins" or "org_users"`, privateAccess)
	case auth == "public" && privateAccess != "":
		return errors.New(`--private-access only applies when --url-auth is "sprite" (private URLs)`)
	}

	name, err := s.spriteName(ctx, flag.FirstArg(ctx))
	if err != nil {
		return err
	}

	// Resources go first, in a request of their own: the API answers them
	// with a stream rather than the sprite, and is likelier to refuse them,
	// which then leaves the sprite unchanged. So is a Sprites 1 sprite.
	var resources json.RawMessage
	if config != nil {
		if err := s.requireSprites2(ctx, name, "changing resources or idle settings"); err != nil {
			return err
		}

		if resources, err = updateResources(ctx, s, name, config); err != nil {
			return fmt.Errorf("failed to update sprite: %w", err)
		}
	}

	if settings {
		req := &sprites.UpdateSpriteRequest{
			Labels:      labels,
			ClearLabels: clearLabels,
		}

		if auth != "" || privateAccess != "" {
			req.URLSettings = &sprites.URLSettings{Auth: auth, PrivateAccess: privateAccess}
		}

		if err := s.Client.UpdateSprite(ctx, name, req); err != nil {
			if config != nil {
				return fmt.Errorf("updated sprite %s's resources, but failed to update its other settings: %w", name, err)
			}

			return fmt.Errorf("failed to update sprite: %w", err)
		}
	}

	if flag.GetBool(ctx, "json") {
		sprite, err := s.Client.GetSprite(ctx, name)
		if err != nil {
			return fmt.Errorf("updated sprite %s, but failed to read back its config: %w", name, err)
		}

		return printConfig(ctx, sprite, resources)
	}

	fmt.Fprintf(io.Out, "Updated %s\n", name)

	if config != nil {
		fmt.Fprintln(io.Out, "Resource and idle changes take effect at the sprite's next cold start.")
	}

	return nil
}

func newURL() *cobra.Command {
	const (
		short = "Show a sprite's URL"

		long = `Show a sprite's always-on HTTP URL and who may reach it.

To change who may reach it, use 'fly sprites config update --url-auth'.
`
	)

	cmd := newCommand("url [flags] [sprite-name]", short, long, runURL)
	setSpriteArgs(cmd, spriteArgsName)
	cmd.Args = cobra.MaximumNArgs(1)

	flag.Add(cmd, flag.JSONOutput())

	cmd.AddCommand(newURLUpdate())

	return cmd
}

func runURL(ctx context.Context, s *session) error {
	name, err := s.spriteName(ctx, flag.FirstArg(ctx))
	if err != nil {
		return err
	}

	return printURL(ctx, s, name, true)
}

func printURL(ctx context.Context, s *session, name string, withAuth bool) error {
	io := iostreams.FromContext(ctx)

	sprite, err := s.Client.GetSprite(ctx, name)
	if err != nil {
		return fmt.Errorf("failed to get sprite info: %w", err)
	}

	if withAuth && flag.GetBool(ctx, "json") {
		return writeJSON(io.Out, struct {
			Sprite string `json:"sprite"`
			URL    string `json:"url"`
			Auth   string `json:"auth"`
		}{name, sprite.URL, urlAuth(sprite)})
	}

	if sprite.URL == "" {
		fmt.Fprintf(io.Out, "No URL available for sprite %s\n", name)
		return nil
	}

	fmt.Fprintf(io.Out, "URL: %s\n", sprite.URL)

	if withAuth {
		auth := urlAuth(sprite)
		fmt.Fprintf(io.Out, "Auth: %s\n", auth)

		if auth == "sprite" {
			printPrivateURLHint(io, name, s.Org, urlPrivateAccess(sprite))
		}
	}

	return nil
}

// printPrivateURLHint says who can open a private URL and how to make it
// public. It goes to stderr so scripts reading stdout are unaffected. The
// command names the org when the session has one, since it may have come from
// --org or FLY_ORG and a pasted command would otherwise use the saved default.
func printPrivateURLHint(io *iostreams.IOStreams, name, org, access string) {
	target := name
	if org != "" {
		target += " --org " + org
	}

	switch access {
	case "admins":
		fmt.Fprintf(io.ErrOut, "\nPrivate: only signed-in org admins can open it.\n")
	case "org_users":
		fmt.Fprintf(io.ErrOut, "\nPrivate: only signed-in org members can open it.\n")
	default:
		fmt.Fprintf(io.ErrOut, "\nPrivate (private-access: %s).\n", access)
	}

	fmt.Fprintf(io.ErrOut, "Make it public: fly sprites config update %s --url-auth public\n", target)
}

func newURLUpdate() *cobra.Command {
	const (
		short = "Update a sprite's URL authentication"
		long  = short + ".\n"
	)

	cmd := newCommand("update --auth <type> [flags]", short, long, runURLUpdate)
	cmd.Args = cobra.NoArgs
	cmd.Deprecated = "use 'fly sprites config update --url-auth' instead"

	flag.Add(cmd,
		flag.String{
			Name:        "auth",
			Shorthand:   "a",
			Description: `Authentication type: "public" or "sprite"`,
		},
	)

	return cmd
}

func runURLUpdate(ctx context.Context, s *session) error {
	io := iostreams.FromContext(ctx)

	auth := flag.GetString(ctx, "auth")

	switch auth {
	case "":
		return errors.New("--auth is required")
	case "default":
		auth = "sprite"
	case "public", "sprite":
	default:
		return fmt.Errorf(`invalid --auth %q: must be "public" or "sprite"`, auth)
	}

	name, err := s.spriteName(ctx, "")
	if err != nil {
		return err
	}

	if err := s.Client.UpdateURLSettings(ctx, name, &sprites.URLSettings{Auth: auth}); err != nil {
		return fmt.Errorf("failed to update URL settings: %w", err)
	}

	fmt.Fprintf(io.Out, "Updated URL settings for sprite %s\n", name)
	fmt.Fprintf(io.Out, "Auth: %s\n", auth)

	return printURL(ctx, s, name, false)
}
