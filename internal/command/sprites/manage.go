package sprites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	sprites "github.com/superfly/sprites-go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/superfly/flyctl/internal/env"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/internal/tracing"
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

A sprite runs a base Ubuntu image, or the image --image names, with a
writable overlay that holds your changes. It pauses when idle and resumes on
demand. An image needs an explicit tag other than "latest", or a digest; a
private one needs registry credentials from --image-auth or
--image-auth-from-docker.

These options require Sprites 2: --max-cpus, --max-ram-gb, --max-disk-gb,
--ephemeral-disk, --idle-timeout, --no-auto-idle, --image and its auth
options, --init, --service, --no-start, --required-label and
--external-group-id. You can use --label on either version.

After creating the sprite, this command opens a console in it unless
--skip-console or --json is passed or flyctl isn't running interactively: no
terminal, FLY_NO_PROMPT=1, or a coding agent ran it. When it skips the console
for one of those reasons, it says so and prints the command that opens one.
`
	)

	cmd := newCommand("create [flags] [sprite-name]", short, long, runCreate)
	setSpriteArgs(cmd, spriteArgsNew)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = `  fly sprites create my-sprite
  fly sprites create -o my-org dev-sprite --label env:dev
  fly sprites create my-sprite --skip-console
  fly sprites create my-sprite --max-cpus 4 --max-ram-gb 8 --idle-timeout 10m
  fly sprites create my-sprite --image ghcr.io/acme/app:1.2.3 --image-auth-from-docker
  fly sprites create my-sprite --service web:3000 --service db:5432:tcp --no-start`

	flag.Add(cmd,
		flag.YesNoop(),
		flag.JSONOutput(),
		flag.Bool{
			Name:        "skip-console",
			Description: "Exit after creating the sprite instead of opening a console",
		},
		flag.StringArray{
			Name:        "label",
			Description: "Label to add to the sprite (can be repeated)",
		},
	)
	flag.Add(cmd, resourceFlags(true)...)
	flag.Add(cmd, createOnlyFlags()...)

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

	config, extra, err := createOptions(ctx, config)
	if err != nil {
		return err
	}

	secrets, err := parseSecrets(flag.GetStringArray(ctx, "secret"))
	if err != nil {
		return err
	}

	labels := flag.GetStringArray(ctx, "label")
	body := createRequest(name, labels, config, secrets, extra)
	if body != nil {
		if err := s.checkCreateBackend(ctx); err != nil {
			return err
		}
	}

	jsonOut := jsonOutput(ctx)
	progress := progressOut(ctx)

	fmt.Fprintf(progress, "Creating sprite %s in organization %s...\n", colorize.Bold(name), s.orgDisplay())

	start := time.Now()

	var sprite *sprites.Sprite
	if body != nil {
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

	if flag.GetBool(ctx, "no-start") {
		// A hint, like the skipped-console one below, so it goes to stderr.
		fmt.Fprintf(io.ErrOut, "The sprite is not started. Start it with: fly sprites start %s\n", sprite.Name())
		return nil
	}

	if flag.GetBool(ctx, "skip-console") {
		return nil
	}

	if !io.IsInteractive() {
		// Say why, so a skipped console doesn't read as a broken command.
		// stderr keeps stdout as it was for scripts.
		fmt.Fprintf(io.ErrOut, "Not opening a console because %s. Open one with: %s\n",
			consoleSkipReason(io), openConsoleHint(s, sprite.Name()))

		return nil
	}

	fmt.Fprintln(io.Out, "Connecting to console...")

	tracing.FinishWorkflow(ctx)

	return openConsole(ctx, sprite, true)
}

// consoleSkipReason says why create didn't open a console. It blames a
// coding agent only when the agent is what turned prompts off: with a
// terminal and FLY_NO_PROMPT unset, as internal/cli's promptsOffReason does.
// AgentRun alone is set even when no terminal or FLY_NO_PROMPT=1 decided.
func consoleSkipReason(io *iostreams.IOStreams) string {
	marker := io.AgentRun()
	if marker != "" && io.IsStdinTTY() && io.IsStdoutTTY() && os.Getenv("FLY_NO_PROMPT") == "" {
		return marker + " is set, which means a coding agent ran this command"
	}

	return "flyctl isn't running in a terminal or FLY_NO_PROMPT is set"
}

// openConsoleHint is the command that opens a console in the new sprite.
// fly sprites console takes the sprite only from --sprite, and the org is
// named so it works where the sprite's org isn't the default.
func openConsoleHint(s *session, name string) string {
	cmd := "fly sprites console --sprite " + name
	if s.Org != "" {
		cmd += " --org " + s.Org
	}

	return cmd
}

func newDestroy() *cobra.Command {
	const (
		short = "Destroy a sprite"

		long = `Permanently destroy a sprite and all of its data, including its checkpoints.
This cannot be undone.

A Sprites 2 sprite is deleted in the background, and its name can't be used
again until that finishes. --wait waits up to 2 minutes for the sprite to be
gone, and fails if it isn't.
`
	)

	cmd := newCommand("destroy [flags] [sprite-name]", short, long, runDestroy)
	setSpriteArgs(cmd, spriteArgsName)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Aliases = []string{"delete", "rm"}

	flag.Add(cmd,
		flag.Yes(),
		flag.JSONOutput(),
		flag.Bool{
			Name:        "wait",
			Description: "Wait for the sprite to be gone, so that its name can be used again",
		},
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

	// Record intent only after confirmation. A missing target fails this
	// command, unlike an idempotent cleanup of a trial Sprite.
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String("sprites.delete.intent", "explicit"),
		attribute.Bool("sprites.delete.accept_absent", false),
	)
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

	if flag.GetBool(ctx, "wait") {
		if err := awaitDestroyed(ctx, s, name); err != nil {
			return err
		}
	}

	if jsonOutput(ctx) {
		return writeJSON(io.Out, struct {
			Sprite    string `json:"sprite"`
			Destroyed bool   `json:"destroyed"`
		}{name, true})
	}

	fmt.Fprintf(io.Out, "%s Sprite %s destroyed\n", colorize.SuccessIcon(), colorize.Bold(name))

	return nil
}

var (
	// destroyWait is how long destroy --wait waits for a sprite to be gone.
	destroyWait = 2 * time.Minute

	// destroyPollInterval is how often destroy checks whether it is.
	destroyPollInterval = time.Second
)

// awaitDestroyed waits until a sprite whose destroy the API accepted is gone.
// Sprites 2 deletes in the background: until that finishes, the sprite is
// still there with the status "deleting", and its name can't be used again. It
// returns an error if the sprite isn't seen to be gone within destroyWait, or
// if the API refuses to say, as with a token that may destroy but not read it.
func awaitDestroyed(ctx context.Context, s *session, name string) error {
	waitCtx, cancel := context.WithTimeout(ctx, destroyWait)
	defer cancel()

	// lastErr is the failure of the last check that ended before the wait
	// did, reported if the wait runs out.
	var lastErr error

	for waiting := false; ; {
		var info struct {
			Status string `json:"status"`
		}
		err := s.getJSON(waitCtx, spritePath(name, ""), &info)
		if waitCtx.Err() == nil {
			lastErr = err
		}

		// A sprite that isn't being deleted is a new one with the same name.
		if err == nil && info.Status != "deleting" {
			return nil
		}

		var apiErr *sprites.APIError
		if errors.As(err, &apiErr) {
			switch status := apiErr.StatusCode; {
			case status == http.StatusNotFound:
				return nil
			case status < 500 && status != http.StatusTooManyRequests:
				return fmt.Errorf("the API accepted the destroy of sprite %s, but flyctl could not check that it is gone: %w", name, err)
			}
		}

		// A failure that isn't an answer from the API, such as a certificate
		// error or a host that doesn't exist, won't pass on a retry. The end of
		// the wait itself is reported below.
		if err != nil && apiErr == nil && waitCtx.Err() == nil && !isRetryable(err) {
			return fmt.Errorf("the API accepted the destroy of sprite %s, but flyctl could not check that it is gone: %w", name, err)
		}

		if err == nil && !waiting {
			waiting = true
			fmt.Fprintf(progressOut(ctx), "Sprite %s is being deleted; waiting for it to finish...\n", name)
		}

		// Any other failure may pass, so it is tried again.
		select {
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}

			check := "fly sprites info " + name
			if s.Org != "" {
				check += " --org " + s.Org
			}

			msg := fmt.Sprintf("the API accepted the destroy of sprite %s, but it was not seen to finish within %s", name, destroyWait)
			if lastErr != nil {
				msg += fmt.Sprintf("; the last check failed: %v", lastErr)
			}

			return flyerr.WithSuggestion(
				errors.New(msg),
				"The delete continues without flyctl. Check on it with '"+check+"'.",
			)
		case <-time.After(retryWait(err, destroyPollInterval)):
		}
	}
}

// printCancelled says a declined command did nothing: on stdout, unless
// --json reserves stdout for a result.
func printCancelled(ctx context.Context) {
	ios := iostreams.FromContext(ctx)

	out := ios.Out
	if jsonOutput(ctx) {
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

	// This runs without a session or flyctl's config, so read FLY_JSON here.
	if jsonOut, _ := cmd.Flags().GetBool("json"); jsonOut || env.IsTruthy("FLY_JSON") {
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

	if jsonOutput(ctx) {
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

	if jsonOutput(ctx) {
		out := infoJSON{spriteJSON: spriteToJSON(sprite)}
		if reach != nil {
			out.Discovery, out.ServiceGrants = reach.discovery, reach.grants
			out.SpendLimit = reach.spendLimit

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
	field("Status", statusText(sprite.Status, sprite.StopReason))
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

	if reach != nil && reach.spendLimit != nil {
		limit, month := reach.spendLimit.describe(sprite.Name())
		field("Spend limit", limit)
		field("This month", month)
	}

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

		long = `Show a sprite's URL authentication, private access setting, labels, access
policy, resources, idle policy, init and image.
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

	var view spriteConfigView
	if err := s.getJSON(ctx, spritePath(name, ""), &view); err != nil {
		return fmt.Errorf("failed to get sprite config: %w", err)
	}

	if view.Name == "" {
		view.Name = name
	}

	return printConfig(ctx, &view)
}

// spriteConfigView is the part of a sprite, as the API describes it, that
// config shows.
type spriteConfigView struct {
	Name        string `json:"name"`
	URLSettings *struct {
		Auth          string `json:"auth"`
		PrivateAccess string `json:"private_access"`
		Services      map[string]struct {
			Auth string `json:"auth"`
		} `json:"services"`
	} `json:"url_settings"`
	Labels       []string        `json:"labels"`
	Config       json.RawMessage `json:"config"`
	AccessPolicy *struct {
		RequiredLabels []string `json:"required_labels"`
	} `json:"access_policy"`
	ExternalGroupID string `json:"external_group_id"`
}

// configJSON is a sprite's configuration as printed by --json. Resources
// holds the sprite's config: its resource and idle settings, init and image.
type configJSON struct {
	Sprite          string            `json:"sprite"`
	URLAuth         string            `json:"url_auth"`
	PrivateAccess   string            `json:"private_access"`
	ServiceAuth     map[string]string `json:"service_url_auth,omitempty"`
	Labels          []string          `json:"labels"`
	RequiredLabels  []string          `json:"required_labels"`
	ExternalGroupID string            `json:"external_group_id,omitempty"`
	Resources       json.RawMessage   `json:"resources,omitempty"`
}

func (v *spriteConfigView) toJSON() configJSON {
	out := configJSON{
		Sprite:          v.Name,
		URLAuth:         "sprite",
		PrivateAccess:   "admins",
		Labels:          v.Labels,
		RequiredLabels:  []string{},
		ExternalGroupID: v.ExternalGroupID,
	}

	if out.Labels == nil {
		out.Labels = []string{}
	}

	if us := v.URLSettings; us != nil {
		if us.Auth != "" {
			out.URLAuth = us.Auth
		}
		if us.PrivateAccess != "" {
			out.PrivateAccess = us.PrivateAccess
		}

		for name, svc := range us.Services {
			if svc.Auth == "" {
				continue
			}
			if out.ServiceAuth == nil {
				out.ServiceAuth = map[string]string{}
			}

			out.ServiceAuth[name] = svc.Auth
		}
	}

	if v.AccessPolicy != nil && v.AccessPolicy.RequiredLabels != nil {
		out.RequiredLabels = v.AccessPolicy.RequiredLabels
	}

	if len(v.Config) > 0 && string(v.Config) != "null" {
		out.Resources = v.Config
	}

	return out
}

// configResourceFields are the config fields config shows, in order, with
// the label for each.
var configResourceFields = []struct{ key, label string }{
	{"max_cpus", "max-cpus"},
	{"max_ram_gb", "max-ram-gb"},
	{"max_disk_gb", "max-disk-gb"},
	{"ephemeral_disk", "ephemeral-disk"},
	{"auto_idle", "auto-idle"},
	{"idle_timeout_ms", "idle-timeout"},
	{"init", "init"},
	{"image_url", "image"},
}

func printConfig(ctx context.Context, view *spriteConfigView) error {
	io := iostreams.FromContext(ctx)
	cfg := view.toJSON()

	if jsonOutput(ctx) {
		return writeJSON(io.Out, cfg)
	}

	field := func(label, value string) {
		fmt.Fprintf(io.Out, "%-19s%s\n", label+":", value)
	}
	list := func(values []string) string {
		if len(values) == 0 {
			return "(none)"
		}

		return strings.Join(values, ", ")
	}

	field("url-auth", cfg.URLAuth)
	field("private-access", cfg.PrivateAccess)

	if len(cfg.ServiceAuth) > 0 {
		names := make([]string, 0, len(cfg.ServiceAuth))
		for name := range cfg.ServiceAuth {
			names = append(names, name)
		}
		sort.Strings(names)

		auth := make([]string, len(names))
		for i, name := range names {
			auth[i] = name + "=" + cfg.ServiceAuth[name]
		}

		field("service-url-auth", strings.Join(auth, ", "))
	}

	field("labels", list(cfg.Labels))
	field("required-labels", list(cfg.RequiredLabels))

	if cfg.ExternalGroupID != "" {
		field("external-group-id", cfg.ExternalGroupID)
	}

	var config map[string]any
	if cfg.Resources == nil || json.Unmarshal(cfg.Resources, &config) != nil || len(config) == 0 {
		return nil
	}

	for _, f := range configResourceFields {
		v, ok := config[f.key]

		switch {
		case !ok || v == nil:
			field(f.label, "(default)")
		case f.key == "idle_timeout_ms":
			if ms, isNum := v.(float64); isNum {
				field(f.label, (time.Duration(ms) * time.Millisecond).String())
			} else {
				field(f.label, fmt.Sprint(v))
			}
		default:
			field(f.label, fmt.Sprint(v))
		}
	}

	return nil
}

func newConfigUpdate() *cobra.Command {
	const (
		short = "Update a sprite's configuration"

		long = `Update a sprite's URL authentication, private access setting, labels,
access policy, resources, idle policy or init.

--url-auth is "public" (no authentication) or "sprite" (private; organization
admins by default, or all organization members with --private-access org_users).
--private-access applies to private URLs and is "admins" (default) or "org_users".
--public-service and --private-service set the same for a named HTTP service's
URL; the "http" service's URL is the sprite's, set with --url-auth.

--required-label replaces the labels a token must allow to reach the sprite.

--idle-timeout, --auto-idle, --no-auto-idle and --warm-when-idle apply at
once, to a running sprite too. An idle sprite is suspended by default, so its
next start carries on where it left off; --warm-when-idle warm-stops it
instead, and --auto-idle goes back to the default. CPU, memory and a larger
disk take effect at the sprite's next cold start. The disk cannot shrink.

--init sets what runs as the sprite's init: "auto", "systemd" or "none". It
takes effect at the sprite's next cold start; a running or warm sprite keeps
the init it started with until then. 'fly sprites stop --cold' followed by
'fly sprites start' applies it now.
`
	)

	cmd := newCommand("update [flags] [sprite-name]", short, long, runConfigUpdate)
	setSpriteArgs(cmd, spriteArgsName)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = `  fly sprites config update --url-auth public
  fly sprites config update my-sprite --label env:prod --label team:web
  fly sprites config update --clear-labels
  fly sprites config update my-sprite --max-ram-gb 16 --idle-timeout 30m
  fly sprites config update my-sprite --warm-when-idle
  fly sprites config update my-sprite --init none
  fly sprites config update my-sprite --public-service docs --private-service admin
  fly sprites config update my-sprite --required-label team:web`

	flag.Add(cmd,
		flag.YesNoop(),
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
			Description: "Label to add to the sprite (can be repeated)",
		},
		flag.Bool{
			Name:        "clear-labels",
			Description: "Remove the sprite's labels, keeping only those --label adds",
		},
		flag.StringArray{
			Name:        "public-service",
			Description: "Make a named HTTP service's URL public (can be repeated)",
		},
		flag.StringArray{
			Name:        "private-service",
			Description: "Make a named HTTP service's URL private (controlled by --private-access; can be repeated)",
		},
	)
	flag.Add(cmd, resourceFlags(false)...)
	flag.Add(cmd, accessFlags()...)
	flag.Add(cmd, flag.String{
		Name:        "init",
		Description: `What runs as the sprite's init from its next cold start: "auto", "systemd" or "none"`,
	})

	return cmd
}

// serviceURLAuth returns the url_settings.services the --public-service and
// --private-service flags set, or nil when they set none.
func serviceURLAuth(public, private []string) (map[string]any, error) {
	services := map[string]any{}

	for _, set := range []struct {
		names []string
		auth  string
	}{{public, "public"}, {private, "sprite"}} {
		for _, name := range set.names {
			name = strings.TrimSpace(name)

			switch name {
			case "":
				return nil, errors.New("invalid --public-service or --private-service: the service name is empty")
			case "http":
				return nil, errors.New(`the "http" service's URL is the sprite's: set it with --url-auth`)
			}

			if prev, ok := services[name].(map[string]any); ok && prev["auth"] != set.auth {
				return nil, fmt.Errorf("service %s cannot be both public and private", name)
			}

			services[name] = map[string]any{"auth": set.auth}
		}
	}

	if len(services) == 0 {
		return nil, nil
	}

	return services, nil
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

	initMode, err := initOption(ctx)
	if err != nil {
		return err
	}
	if initMode != "" {
		if config == nil {
			config = map[string]any{}
		}

		config["init"] = initMode
	}

	access, err := accessOptions(ctx)
	if err != nil {
		return err
	}

	serviceAuth, err := serviceURLAuth(flag.GetStringArray(ctx, "public-service"), flag.GetStringArray(ctx, "private-service"))
	if err != nil {
		return err
	}

	settings := auth != "" || privateAccess != "" || len(labels) > 0 || clearLabels || serviceAuth != nil

	switch {
	case !settings && config == nil && access == nil:
		return errors.New("at least one of --url-auth, --private-access, --label, --clear-labels, --public-service, --private-service, --required-label, --clear-required-labels, --external-group-id, --init, or a resource or idle flag is required")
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

	// The API replaces a sprite's labels with the list sent, so --label
	// without --clear-labels sends them with the sprite's current ones.
	if len(labels) > 0 && !clearLabels {
		var current struct {
			Labels []string `json:"labels"`
		}
		if err := s.getJSON(ctx, spritePath(name, ""), &current); err != nil {
			return fmt.Errorf("failed to read the labels of sprite %s: %w", name, err)
		}

		for _, l := range labels {
			if !slices.Contains(current.Labels, l) {
				current.Labels = append(current.Labels, l)
			}
		}

		labels = current.Labels
	}

	// Resources and the access policy go first, in a request of their own:
	// the API answers them with a stream rather than the sprite, and is
	// likelier to refuse them, which then leaves the sprite unchanged. So is
	// a Sprites 1 sprite. They can't share a request with url_settings
	// anyway: given url_settings, the API applies only those. If the second
	// request fails, the error names what the first one changed.
	var resources json.RawMessage
	if config != nil || access != nil {
		if err := s.requireSprites2(ctx, name, "changing resources, idle, init or access settings"); err != nil {
			return err
		}

		body := map[string]any{}
		if config != nil {
			body["config"] = config
		}
		for k, v := range access {
			body[k] = v
		}

		if resources, err = updateResources(ctx, s, name, body); err != nil {
			return fmt.Errorf("failed to update sprite: %w", err)
		}
	}

	if settings {
		body := map[string]any{}
		switch {
		case clearLabels && len(labels) == 0:
			body["labels"] = []string{}
		case len(labels) > 0:
			body["labels"] = labels
		}

		if auth != "" || privateAccess != "" || serviceAuth != nil {
			urlSettings := map[string]any{}
			if auth != "" {
				urlSettings["auth"] = auth
			}
			if privateAccess != "" {
				urlSettings["private_access"] = privateAccess
			}
			if serviceAuth != nil {
				urlSettings["services"] = serviceAuth
			}

			body["url_settings"] = urlSettings
		}

		resp, err := s.apiCall(ctx, http.MethodPut, spritePath(name, ""), body)
		if err != nil {
			if config != nil || access != nil {
				return fmt.Errorf("updated sprite %s's %s, but failed to update its %s: %w",
					name, settingNames(config != nil, "resources", access != nil, "access settings"),
					settingNames(body["labels"] != nil, "labels", body["url_settings"] != nil, "URL settings"), err)
			}

			return fmt.Errorf("failed to update sprite: %w", err)
		}
		resp.Body.Close() //nolint:errcheck
	}

	if jsonOutput(ctx) {
		var view spriteConfigView
		if err := s.getJSON(ctx, spritePath(name, ""), &view); err != nil {
			return fmt.Errorf("updated sprite %s, but failed to read back its config: %w", name, err)
		}

		if view.Name == "" {
			view.Name = name
		}

		// The update's own reply is fresher than a read that may race it.
		if config != nil && resources != nil {
			view.Config = resources
		}

		return printConfig(ctx, &view)
	}

	fmt.Fprintf(io.Out, "Updated %s\n", name)

	if hasColdStartResources(config) {
		fmt.Fprintln(io.Out, "CPU, memory and disk changes take effect at the sprite's next cold start.")
	}

	if initMode != "" {
		fmt.Fprintln(io.Out, "The init change takes effect at the sprite's next cold start.")
	}

	return nil
}

// settingNames names the settings of a sprite update that are set, a and b,
// such as "resources", "access settings" or "resources and access settings".
func settingNames(hasA bool, a string, hasB bool, b string) string {
	switch {
	case hasA && hasB:
		return a + " and " + b
	case hasA:
		return a
	default:
		return b
	}
}

// hasColdStartResources reports whether config changes a resource that only
// takes effect at the next cold start. Idle settings apply at once.
func hasColdStartResources(config map[string]any) bool {
	for _, key := range []string{"max_cpus", "max_ram_gb", "max_disk_gb"} {
		if _, ok := config[key]; ok {
			return true
		}
	}

	return false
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

	if withAuth && jsonOutput(ctx) {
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
