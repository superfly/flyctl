package sprites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

func newAutomations() *cobra.Command {
	const (
		short = "Manage a sprite's scheduled automations"

		long = `List, create, change, pause, resume, run and delete a sprite's automations.
An automation runs one action on a five-field cron schedule, even while the
sprite is asleep: --wake wakes the sprite, --exec runs a command in it.

Cron fields match UTC unless the automation is created with --timezone, such
as America/New_York; reported times are UTC. A zone cannot be changed in
place: delete and recreate the automation to move it to another zone.
`
	)

	cmd := command.New("automations", short, long, nil)
	cmd.Aliases = []string{"automation"}

	cmd.AddCommand(
		newAutomationsList(),
		newAutomationsGet(),
		newAutomationsPut("create"),
		newAutomationsPut("update"),
		newAutomationsToggle("pause"),
		newAutomationsToggle("resume"),
		newAutomationsRun(),
		newAutomationsDelete(),
	)

	return cmd
}

// automationNameFormat is the API's rule for automation names.
var automationNameFormat = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

const automationNameRule = "an automation name must start with a letter or number and contain at most 64 letters, numbers, underscores or hyphens"

// automationPath is the API path of a sprite's automations, or of the one
// named name when it is not empty.
func automationPath(sprite, name string) string {
	if name == "" {
		return spritePath(sprite, "automations")
	}

	return spritePath(sprite, "automations/"+url.PathEscape(name))
}

// automationPositionals returns the arguments before "--", which name the
// sprite and automation; those after it are a command.
func automationPositionals(args []string, atDash int) (positional, command []string) {
	if atDash < 0 {
		return args, nil
	}

	return args[:atDash], args[atDash:]
}

// automationArgs validates [sprite-name] <name>, with a command after "--"
// only where withCommand allows one.
func automationArgs(withCommand bool) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		positional, command := automationPositionals(args, cmd.ArgsLenAtDash())

		switch {
		case len(command) > 0 && !withCommand:
			return fmt.Errorf("%s takes no command", cmd.Name())
		case len(positional) == 0:
			return errors.New("an automation name is required")
		case len(positional) > 2 && withCommand:
			return errors.New("too many arguments: put the command to run after --, as in --exec -- echo hello")
		case len(positional) > 2:
			return errors.New("too many arguments: expected [sprite-name] <automation>")
		}

		return nil
	}
}

// automationTarget returns the sprite and automation a command names, and
// the command after "--", if any. It checks the sprite runs on Sprites 2,
// the only one with automations.
func automationTarget(ctx context.Context, s *session) (sprite, name string, command []string, err error) {
	fs := flag.FromContext(ctx)
	positional, command := automationPositionals(fs.Args(), fs.ArgsLenAtDash())

	var spriteArg string
	if len(positional) == 2 {
		spriteArg = positional[0]
	}
	name = positional[len(positional)-1]

	if !automationNameFormat.MatchString(name) {
		return "", "", nil, fmt.Errorf("invalid automation name %q: %s", name, automationNameRule)
	}

	if sprite, err = s.spriteName(ctx, spriteArg); err != nil {
		return "", "", nil, err
	}

	if err := s.requireSprites2(ctx, sprite, "automations"); err != nil {
		return "", "", nil, err
	}

	return sprite, name, command, nil
}

// automationInfo holds the fields of an automation the commands print as
// text. --json prints the API's object as it came.
type automationInfo struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	When    struct {
		Type       string `json:"type"`
		Expression string `json:"expression"`
		Timezone   string `json:"timezone"`
	} `json:"when"`
	Action struct {
		Type    string   `json:"type"`
		Argv    []string `json:"argv"`
		Timeout *int     `json:"timeout"`
		After   string   `json:"after"`
	} `json:"action"`
	NextRuns        []string        `json:"next_runs"`
	CreatedAt       string          `json:"created_at"`
	LastTriggeredAt string          `json:"last_triggered_at"`
	LastSkippedAt   string          `json:"last_skipped_at"`
	LastSkipReason  json.RawMessage `json:"last_skip_reason"`
	LastFinishedAt  string          `json:"last_finished_at"`
	LastExitCode    *int            `json:"last_exit_code"`
	LastError       json.RawMessage `json:"last_error"`
}

// schedule describes when the automation runs, such as
// "*/5 * * * * (Europe/Paris)".
func (a *automationInfo) schedule() string {
	switch {
	case a.When.Type != "" && a.When.Type != "cron":
		return a.When.Type
	case a.When.Timezone != "" && a.When.Timezone != "UTC" && a.When.Timezone != "Etc/UTC":
		return a.When.Expression + " (" + a.When.Timezone + ")"
	default:
		return a.When.Expression
	}
}

// action describes what the automation does, such as "exec: date".
func (a *automationInfo) action() string {
	switch a.Action.Type {
	case "exec":
		return "exec: " + quoteArgv(a.Action.Argv)
	case "":
		return "wake"
	default:
		return a.Action.Type
	}
}

// quoteArgv joins a command's arguments for display, quoting those a shell
// would split, so "sh -c 'date >> /tmp/log'" reads as it was given.
func quoteArgv(argv []string) string {
	quoted := make([]string, len(argv))
	for i, arg := range argv {
		if arg == "" || strings.ContainsAny(arg, " \t\n'\"\\$`|&;<>()*?[]#~") {
			arg = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
		}

		quoted[i] = arg
	}

	return strings.Join(quoted, " ")
}

// state is "enabled" or "paused".
func (a *automationInfo) state() string {
	if a.Enabled {
		return "enabled"
	}

	return "paused"
}

// nextRun is when the schedule next fires, or "" when paused.
func (a *automationInfo) nextRun() string {
	if len(a.NextRuns) == 0 {
		return ""
	}

	return a.NextRuns[0]
}

// lastRun describes the latest run: when it finished and how.
func (a *automationInfo) lastRun() string {
	switch {
	case a.LastFinishedAt == "" && a.LastTriggeredAt != "":
		return a.LastTriggeredAt + " (running)"
	case a.LastFinishedAt == "":
		return ""
	}

	result := a.LastFinishedAt
	switch {
	case jsonText(a.LastError) != "":
		result += " (error: " + jsonText(a.LastError) + ")"
	case a.LastExitCode != nil:
		result += " (exit " + strconv.Itoa(*a.LastExitCode) + ")"
	}

	return result
}

// jsonText renders a JSON value the API sends as a string or an object as
// text, or "" for null.
func jsonText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}

	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}

	return string(raw)
}

func newAutomationsList() *cobra.Command {
	const (
		short = "List a sprite's automations"

		long = `List a sprite's automations with their schedule, action, whether they are
enabled, when they next run and how they last ran.
`
	)

	cmd := newCommand("list [flags] [sprite-name]", short, long, runAutomationsList)
	setSpriteArgs(cmd, spriteArgsName)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Aliases = []string{"ls"}
	cmd.Example = `  fly sprites automations list my-sprite
  fly sprites automations list --json`

	flag.Add(cmd, flag.JSONOutput())

	return cmd
}

func runAutomationsList(ctx context.Context, s *session) error {
	ios := iostreams.FromContext(ctx)

	name, err := s.spriteName(ctx, flag.FirstArg(ctx))
	if err != nil {
		return err
	}

	if err := s.requireSprites2(ctx, name, "automations"); err != nil {
		return err
	}

	var reply struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := s.getJSON(ctx, automationPath(name, ""), &reply); err != nil {
		return fmt.Errorf("failed to list the automations of sprite %s: %w", name, err)
	}

	if reply.Data == nil {
		reply.Data = []json.RawMessage{}
	}

	if jsonOutput(ctx) {
		return writeJSON(ios.Out, struct {
			Sprite      string            `json:"sprite"`
			Automations []json.RawMessage `json:"automations"`
		}{name, reply.Data})
	}

	if len(reply.Data) == 0 {
		fmt.Fprintf(ios.Out, "Sprite %s has no automations\n", name)

		return nil
	}

	rows := make([][]string, 0, len(reply.Data))
	for _, raw := range reply.Data {
		var a automationInfo
		if err := json.Unmarshal(raw, &a); err != nil {
			return fmt.Errorf("failed to read an automation: %w", err)
		}

		rows = append(rows, []string{a.Name, a.schedule(), a.action(), a.state(), a.nextRun(), a.lastRun()})
	}

	return render.Table(ios.Out, "", rows, "Name", "Schedule", "Action", "State", "Next run", "Last run")
}

func newAutomationsGet() *cobra.Command {
	const (
		short = "Show an automation"

		long = `Show one automation: its schedule, action, state, next runs and the result of
its latest run, including the exit code and error of an exec action.
`
	)

	cmd := newCommand("get [flags] [sprite-name] <automation>", short, long, runAutomationsGet)
	setSpriteArgs(cmd, spriteArgsBeforeLast)
	cmd.Args = automationArgs(false)
	cmd.Aliases = []string{"show", "status"}
	cmd.Example = `  fly sprites automations get nightly
  fly sprites automations get my-sprite nightly --json`

	flag.Add(cmd, flag.JSONOutput())

	return cmd
}

func runAutomationsGet(ctx context.Context, s *session) error {
	sprite, name, _, err := automationTarget(ctx, s)
	if err != nil {
		return err
	}

	var reply struct {
		Data json.RawMessage `json:"data"`
	}
	if err := s.getJSON(ctx, automationPath(sprite, name), &reply); err != nil {
		return fmt.Errorf("failed to get automation %s: %w", name, err)
	}

	return printAutomation(ctx, sprite, reply.Data, "")
}

// printAutomation prints an automation the API returned: as JSON with --json,
// otherwise its details after an optional line saying what was done.
func printAutomation(ctx context.Context, sprite string, raw json.RawMessage, done string) error {
	ios := iostreams.FromContext(ctx)
	colorize := ios.ColorScheme()

	if jsonOutput(ctx) {
		return writeJSON(ios.Out, struct {
			Sprite     string          `json:"sprite"`
			Automation json.RawMessage `json:"automation"`
		}{sprite, raw})
	}

	var a automationInfo
	if err := json.Unmarshal(raw, &a); err != nil {
		return fmt.Errorf("failed to read the automation: %w", err)
	}

	if done != "" {
		fmt.Fprintf(ios.Out, "%s %s automation %s on sprite %s\n", colorize.SuccessIcon(), done, colorize.Bold(a.Name), colorize.Bold(sprite))
	}

	field := func(label, value string) {
		if value != "" {
			fmt.Fprintf(ios.Out, "%-18s %s\n", label+":", value)
		}
	}

	field("Name", a.Name)
	field("Schedule", a.schedule())
	field("Action", a.action())
	if a.Action.Timeout != nil {
		field("Timeout", (time.Duration(*a.Action.Timeout) * time.Second).String())
	}
	field("After", a.Action.After)
	field("State", a.state())
	field("Next runs", strings.Join(a.NextRuns, ", "))
	field("Last run", a.lastRun())
	if jsonText(a.LastSkipReason) != "" {
		field("Last skipped", strings.TrimSpace(a.LastSkippedAt+" ("+jsonText(a.LastSkipReason)+")"))
	}

	return nil
}

// newAutomationsPut builds 'create' or 'update'. Both are the API's named
// put: create can change an existing automation, and update can save a new
// one given a schedule.
func newAutomationsPut(action string) *cobra.Command {
	var (
		short, long, example string
		usage                = action + " [flags] [sprite-name] <automation> [-- <command>...]"
	)

	switch action {
	case "create":
		short = "Create an automation"
		long = `Create an automation that runs on a five-field cron schedule. --wake wakes
the sprite (for --timeout, or its usual idle time); --exec, or a command after
--, runs that command in the sprite. Commands are argv, not shell syntax: use
sh -c '...' for pipes, redirects and variables. --argv takes the command as a
JSON array instead.

Start an exec automation --paused, try it with 'fly sprites automations run',
check the result with 'get', then 'resume' it. Creating an automation with an
existing name changes that automation. -f reads the definition as JSON,
{"when": ..., "action": ..., "enabled": ...}, as the Sprites API takes it.
`
		example = `  fly sprites automations create nightly --cron '0 3 * * *' --exec -- sh -c 'make backup'
  fly sprites automations create warmup --cron '0 8 * * MON-FRI' --timezone America/New_York --wake --timeout 15m
  fly sprites automations create check --cron '*/5 * * * *' --paused --after sleep_if_woken --argv '["curl","-fsS","https://example.org"]'`
	default:
		short = "Change an automation"
		long = `Change an automation's schedule, action or state. Settings left out keep
their values; a new --wake or --exec action replaces the whole action, and a
new --cron the whole schedule. --timezone needs --cron and cannot move an
automation to a different zone. -f reads the changes as JSON, as the Sprites
API takes them.
`
		example = `  fly sprites automations update nightly --cron '30 3 * * *'
  fly sprites automations update nightly --exec --after sleep -- make backup`
	}

	cmd := newCommand(usage, short, long, func(ctx context.Context, s *session) error {
		return runAutomationsPut(ctx, s, action)
	})
	setSpriteArgs(cmd, spriteArgsBeforeLast)
	setCommandAfterDash(cmd)
	cmd.Args = automationArgs(true)
	cmd.Example = example

	flag.Add(cmd,
		flag.YesNoop(),
		flag.JSONOutput(),
		flag.String{Name: "cron", Description: "Five-field cron schedule, such as '*/15 * * * *'"},
		flag.String{Name: "timezone", Description: "IANA time zone the schedule follows, such as America/New_York (default UTC); needs --cron"},
		flag.Bool{Name: "wake", Description: "Wake the sprite on schedule"},
		flag.Bool{Name: "exec", Description: "Run the command after -- in the sprite on schedule"},
		flag.String{Name: "argv", Description: `Command to run, as a JSON array such as '["make","backup"]', instead of one after --`},
		flag.Duration{Name: "timeout", Description: "How long the sprite stays awake (--wake) or the command may run (--exec), 1s to 24h"},
		flag.String{Name: "after", Description: "What happens to the sprite after an exec run: none, sleep_if_woken or sleep"},
		flag.Bool{Name: "paused", Description: "Save the automation paused; resume it with 'fly sprites automations resume'"},
		flag.String{Name: "file", Shorthand: "f", Description: "JSON file with the definition, or - for standard input, instead of the flags above"},
	)

	return cmd
}

func runAutomationsPut(ctx context.Context, s *session, action string) error {
	sprite, name, command, err := automationTarget(ctx, s)
	if err != nil {
		return err
	}

	body, err := automationBody(ctx, action, command)
	if err != nil {
		return err
	}

	resp, err := s.apiCall(ctx, http.MethodPut, automationPath(sprite, name), body)
	if err != nil {
		return fmt.Errorf("failed to %s automation %s: %w", action, name, err)
	}
	defer resp.Body.Close() //nolint:errcheck

	var reply struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		return fmt.Errorf("failed to read the automation: %w", err)
	}

	done := "Created"
	if action == "update" {
		done = "Updated"
	}

	return printAutomation(ctx, sprite, reply.Data, done)
}

// automationAttrFlags are the flags that build a definition, which -f
// replaces.
var automationAttrFlags = []string{"cron", "timezone", "wake", "exec", "argv", "timeout", "after", "paused"}

// automationBody builds the body of a create or update from the flags or
// the -f file, as the SSH 'automation create|update' command does.
func automationBody(ctx context.Context, action string, command []string) (map[string]any, error) {
	fs := flag.FromContext(ctx)
	create := action == "create"

	if path := flag.GetString(ctx, "file"); path != "" {
		for _, name := range automationAttrFlags {
			if fs.Changed(name) {
				return nil, fmt.Errorf("--file replaces --%s: pass one or the other", name)
			}
		}

		if len(command) > 0 {
			return nil, errors.New("--file replaces a command after --: pass one or the other")
		}

		data, err := readPolicyFile(iostreams.FromContext(ctx), path)
		if err != nil {
			return nil, err
		}

		var body map[string]any
		if err := json.Unmarshal(data, &body); err != nil || body == nil {
			return nil, fmt.Errorf(`%s must hold a JSON object, such as {"when": {"type": "cron", "expression": "0 3 * * *"}}`, path)
		}

		switch {
		case create && body["when"] == nil:
			return nil, fmt.Errorf(`%s must set "when" to create an automation`, path)
		case !create && len(body) == 0:
			return nil, fmt.Errorf("%s has no changes", path)
		}

		return body, nil
	}

	var (
		cron     = flag.GetString(ctx, "cron")
		timezone = flag.GetString(ctx, "timezone")
		wake     = flag.GetBool(ctx, "wake")
		exec     = flag.GetBool(ctx, "exec")
		argvJSON = flag.GetString(ctx, "argv")
		timeout  = flag.GetDuration(ctx, "timeout")
		after    = flag.GetString(ctx, "after")
		paused   = flag.GetBool(ctx, "paused")
	)

	if argvJSON != "" {
		if len(command) > 0 {
			return nil, errors.New("pass --argv or a command after --, not both")
		}

		if err := json.Unmarshal([]byte(argvJSON), &command); err != nil || command == nil {
			return nil, fmt.Errorf(`--argv must be a JSON array of strings, such as '["make","backup"]'`)
		}
	}

	// A command means an exec action, so --exec is optional with one.
	if len(command) > 0 || argvJSON != "" {
		exec = true
	}

	timeoutSet := fs.Changed("timeout")

	switch {
	case create && cron == "":
		return nil, errors.New("--cron is required: a five-field cron schedule, such as '0 3 * * *'")
	case cron != "" && (len(cron) > 256 || strings.ContainsAny(cron, "\r\n") || len(strings.Fields(cron)) != 5):
		return nil, fmt.Errorf("invalid --cron %q: a schedule has exactly five fields, such as '*/15 * * * *'", cron)
	case timezone != "" && cron == "":
		return nil, errors.New("--timezone needs --cron")
	case wake && exec:
		return nil, errors.New("choose either --wake or a command to --exec")
	case exec && len(command) == 0:
		return nil, errors.New("--exec needs a command after --, such as --exec -- echo hello, or --argv")
	case after != "" && !exec:
		return nil, errors.New("--after only applies to an exec action")
	case after != "" && after != "none" && after != "sleep_if_woken" && after != "sleep":
		return nil, fmt.Errorf("invalid --after %q: must be none, sleep_if_woken or sleep", after)
	case timeoutSet && (timeout < time.Second || timeout > 24*time.Hour || timeout%time.Second != 0):
		return nil, fmt.Errorf("invalid --timeout %s: must be whole seconds from 1s to 24h", timeout)
	case !create && timeoutSet && !wake && !exec:
		return nil, errors.New("changing --timeout needs the action: pass --wake or a command to --exec")
	case len(command) > 128:
		return nil, errors.New("a command may have at most 128 arguments")
	case len(command) > 0 && command[0] == "":
		return nil, errors.New("the command to run may not be empty")
	}

	body := map[string]any{}

	if cron != "" {
		when := map[string]any{"type": "cron", "expression": cron}
		if timezone != "" {
			when["timezone"] = timezone
		}

		body["when"] = when
	}

	switch {
	case exec:
		act := map[string]any{"type": "exec", "argv": command}
		if timeoutSet {
			act["timeout"] = int(timeout / time.Second)
		}
		if after != "" {
			act["after"] = after
		}

		body["action"] = act
	case wake || (create && timeoutSet):
		act := map[string]any{"type": "wake"}
		if timeoutSet {
			act["timeout"] = int(timeout / time.Second)
		}

		body["action"] = act
	}

	if paused {
		body["enabled"] = false
	}

	if !create && len(body) == 0 {
		return nil, errors.New("nothing to change: pass --cron, --wake, --exec, --paused or --file (use 'resume' to unpause)")
	}

	return body, nil
}

// newAutomationsToggle builds 'pause' or 'resume'.
func newAutomationsToggle(action string) *cobra.Command {
	short := "Pause an automation's schedule"
	long := `Pause an automation: it stops running on schedule until resumed, but keeps
its definition and history and can still be run by hand. A run already
started is not cancelled.
`
	if action == "resume" {
		short = "Resume a paused automation's schedule"
		long = `Resume a paused automation, so it runs on its schedule again. Its
definition and history stay as they are.
`
	}

	cmd := newCommand(action+" [flags] [sprite-name] <automation>", short, long, func(ctx context.Context, s *session) error {
		return runAutomationsToggle(ctx, s, action)
	})
	setSpriteArgs(cmd, spriteArgsBeforeLast)
	cmd.Args = automationArgs(false)
	cmd.Example = fmt.Sprintf(`  fly sprites automations %s nightly
  fly sprites automations %s my-sprite nightly --json`, action, action)

	flag.Add(cmd, flag.JSONOutput())

	return cmd
}

func runAutomationsToggle(ctx context.Context, s *session, action string) error {
	sprite, name, _, err := automationTarget(ctx, s)
	if err != nil {
		return err
	}

	// The SSH command sends only "enabled"; the definition stays as it is.
	resp, err := s.apiCall(ctx, http.MethodPut, automationPath(sprite, name), map[string]any{"enabled": action == "resume"})
	if err != nil {
		return fmt.Errorf("failed to %s automation %s: %w", action, name, err)
	}
	defer resp.Body.Close() //nolint:errcheck

	var reply struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		return fmt.Errorf("failed to read the automation: %w", err)
	}

	done := "Paused"
	if action == "resume" {
		done = "Resumed"
	}

	return printAutomation(ctx, sprite, reply.Data, done)
}

func newAutomationsRun() *cobra.Command {
	const (
		short = "Run an automation now"

		long = `Run an automation's action now, outside its schedule, even while it is
paused. The command returns once the run is accepted, not finished; check its
exit code and error with 'fly sprites automations get'.
`
	)

	cmd := newCommand("run [flags] [sprite-name] <automation>", short, long, runAutomationsRun)
	setSpriteArgs(cmd, spriteArgsBeforeLast)
	cmd.Args = automationArgs(false)
	cmd.Example = `  fly sprites automations run nightly
  fly sprites automations run my-sprite nightly --json`

	flag.Add(cmd, flag.YesNoop(), flag.JSONOutput())

	return cmd
}

func runAutomationsRun(ctx context.Context, s *session) error {
	ios := iostreams.FromContext(ctx)
	colorize := ios.ColorScheme()

	sprite, name, _, err := automationTarget(ctx, s)
	if err != nil {
		return err
	}

	resp, err := s.apiCall(ctx, http.MethodPost, automationPath(sprite, name)+"/run", nil)
	if err != nil {
		return fmt.Errorf("failed to run automation %s: %w", name, err)
	}
	defer resp.Body.Close() //nolint:errcheck

	var reply struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("failed to read the automation: %w", err)
	}

	if jsonOutput(ctx) {
		if reply.Data == nil {
			reply.Data = json.RawMessage("null")
		}

		return writeJSON(ios.Out, struct {
			Sprite     string          `json:"sprite"`
			Automation json.RawMessage `json:"automation"`
		}{sprite, reply.Data})
	}

	fmt.Fprintf(ios.Out, "%s Started automation %s on sprite %s\n", colorize.SuccessIcon(), colorize.Bold(name), colorize.Bold(sprite))
	fmt.Fprintf(ios.Out, "Check its result with: fly sprites automations get %s %s\n", sprite, name)

	return nil
}

func newAutomationsDelete() *cobra.Command {
	const (
		short = "Delete an automation"

		long = `Delete an automation, so it no longer runs. A run already started is not
cancelled. It asks for confirmation unless --yes is set.
`
	)

	cmd := newCommand("delete [flags] [sprite-name] <automation>", short, long, runAutomationsDelete)
	setSpriteArgs(cmd, spriteArgsBeforeLast)
	cmd.Args = automationArgs(false)
	cmd.Aliases = []string{"rm", "remove"}
	cmd.Example = `  fly sprites automations delete nightly
  fly sprites automations delete my-sprite nightly --yes`

	flag.Add(cmd, flag.Yes(), flag.JSONOutput())

	return cmd
}

func runAutomationsDelete(ctx context.Context, s *session) error {
	ios := iostreams.FromContext(ctx)
	colorize := ios.ColorScheme()

	sprite, name, _, err := automationTarget(ctx, s)
	if err != nil {
		return err
	}

	if !flag.GetYes(ctx) {
		msg := fmt.Sprintf("Delete automation %s on sprite %s?", name, sprite)

		switch confirmed, err := confirm(ctx, msg, "deleting an automation"); {
		case err != nil:
			return err
		case !confirmed:
			printCancelled(ctx)
			return nil
		}
	}

	resp, err := s.apiCall(ctx, http.MethodDelete, automationPath(sprite, name), nil)
	if err != nil {
		return fmt.Errorf("failed to delete automation %s: %w", name, err)
	}
	defer resp.Body.Close() //nolint:errcheck

	if jsonOutput(ctx) {
		return writeJSON(ios.Out, struct {
			Sprite  string `json:"sprite"`
			Name    string `json:"name"`
			Deleted bool   `json:"deleted"`
		}{sprite, name, true})
	}

	fmt.Fprintf(ios.Out, "%s Deleted automation %s on sprite %s\n", colorize.SuccessIcon(), colorize.Bold(name), colorize.Bold(sprite))

	return nil
}
