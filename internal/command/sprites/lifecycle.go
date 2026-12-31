package sprites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/iostreams"
)

func newStart() *cobra.Command {
	const (
		short = "Start a sprite"

		long = `Start a sprite the fastest way it can. A warm sprite wakes in about a
second, a suspended one carries on where it left off, and a stopped one boots
from its files. A sprite also starts on its own when a request, exec or
console reaches it.

--cold boots from the sprite's files even when it is warm or suspended,
discarding what was kept in memory. It fails on a sprite that is already
running.
`
	)

	cmd := newCommand("start [flags] [sprite-name]", short, long, runStart)
	setSpriteArgs(cmd, spriteArgsName)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = `  fly sprites start my-sprite
  fly sprites start --cold`

	flag.Add(cmd,
		flag.YesNoop(),
		flag.JSONOutput(),
		flag.Bool{
			Name:        "cold",
			Description: "Boot from the sprite's files, discarding what was kept in memory",
		},
	)

	return cmd
}

func runStart(ctx context.Context, s *session) error {
	name, err := s.spriteName(ctx, flag.FirstArg(ctx))
	if err != nil {
		return err
	}

	if err := s.requireSprites2(ctx, name, "start"); err != nil {
		return err
	}

	body := map[string]any{}
	if flag.GetBool(ctx, "cold") {
		body["cold"] = true
	}

	return runLifecycle(ctx, s, lifecycleOp{
		name:     name,
		path:     "start",
		verb:     "start",
		progress: "Starting",
		body:     body,
		done:     []string{"sprite_resumed", "vm"},
	})
}

func newStop() *cobra.Command {
	const (
		short = "Stop a sprite"

		long = `Stop a running sprite. By default the sprite stops warm: its processes
stop and it stays loaded, so the next start wakes it in about a second.

--cold keeps only the sprite's files and discards anything kept in memory.
--suspend saves the sprite's memory so its next start carries on where it left
off; see 'fly sprites suspend'. --wake-after starts the sprite again after a
delay.

--shutdown-timeout sets how long the sprite's processes get to exit before
they are killed, up to 5m. --force skips the graceful shutdown and asks for
confirmation unless --yes is set.
`
	)

	cmd := newCommand("stop [flags] [sprite-name]", short, long, runStop)
	setSpriteArgs(cmd, spriteArgsName)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = `  fly sprites stop my-sprite
  fly sprites stop --cold
  fly sprites stop --suspend --wake-after 8h
  fly sprites stop --shutdown-timeout 2m
  fly sprites stop my-sprite --force --yes`

	flag.Add(cmd,
		flag.Yes(),
		flag.JSONOutput(),
		flag.Bool{
			Name:        "cold",
			Description: "Keep only the sprite's files, discarding anything kept in memory",
		},
		flag.Bool{
			Name:        "suspend",
			Description: "Save the sprite's memory so its next start carries on where it left off",
		},
		flag.Duration{
			Name:        "wake-after",
			Description: "Start the sprite again after this long, such as 30m or 8h",
		},
		shutdownTimeoutFlag(),
		flag.Bool{
			Name:        "force",
			Description: "Skip the graceful shutdown",
		},
	)

	return cmd
}

func runStop(ctx context.Context, s *session) error {
	var (
		cold    = flag.GetBool(ctx, "cold")
		suspend = flag.GetBool(ctx, "suspend")
		force   = flag.GetBool(ctx, "force")
	)

	switch {
	case cold && suspend:
		return errors.New("--cold and --suspend cannot be combined")
	case suspend && force:
		// The API turns a forced suspend into a cold stop, losing the
		// memory --suspend is meant to keep.
		return errors.New("--suspend and --force cannot be combined: a forced stop discards memory; use --cold --force")
	case force && flag.IsSpecified(ctx, "shutdown-timeout"):
		return errors.New("--shutdown-timeout and --force cannot be combined: a forced stop has no graceful shutdown")
	}

	wakeAfter, err := wakeAfterMS(ctx)
	if err != nil {
		return err
	}

	shutdownTimeout, err := shutdownTimeoutMS(ctx)
	if err != nil {
		return err
	}

	name, err := s.spriteName(ctx, flag.FirstArg(ctx))
	if err != nil {
		return err
	}

	if err := s.requireSprites2(ctx, name, "stop"); err != nil {
		return err
	}

	if force && !flag.GetYes(ctx) {
		msg := fmt.Sprintf("Force-stop sprite %s? Its processes are killed without a graceful shutdown, which can lose unsaved data.", name)

		switch confirmed, err := confirm(ctx, msg, "force-stopping a sprite"); {
		case err != nil:
			return err
		case !confirmed:
			printCancelled(ctx)
			return nil
		}
	}

	body := map[string]any{}

	switch {
	case cold:
		body["cold"] = true
	case suspend:
		body["mode"] = "suspend"
	}

	if force {
		body["force"] = true
	}

	if wakeAfter > 0 {
		body["wake_after_ms"] = wakeAfter
	}

	if shutdownTimeout > 0 {
		body["shutdown_timeout_ms"] = shutdownTimeout
	}

	return runLifecycle(ctx, s, lifecycleOp{
		name:      name,
		path:      "stop",
		verb:      "stop",
		progress:  "Stopping",
		body:      body,
		done:      []string{"sprite_stopped"},
		wakeAfter: flag.GetDuration(ctx, "wake-after"),
	})
}

func newSuspend() *cobra.Command {
	const (
		short = "Suspend a sprite"

		long = `Save a sprite's memory and stop it. Its next start carries on where it
left off, with the same processes and in-memory state, in a few seconds.

A sprite that cannot be suspended, such as one with a network policy or an
ephemeral disk, is stopped warm instead, and the result says why.
--wake-after starts the sprite again after a delay. --shutdown-timeout sets
how long the sprite's processes get to exit before they are killed, up to 5m.
`
	)

	cmd := newCommand("suspend [flags] [sprite-name]", short, long, runSuspend)
	setSpriteArgs(cmd, spriteArgsName)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = `  fly sprites suspend my-sprite
  fly sprites suspend --wake-after 8h
  fly sprites suspend --shutdown-timeout 30s`

	flag.Add(cmd,
		flag.YesNoop(),
		flag.JSONOutput(),
		flag.Duration{
			Name:        "wake-after",
			Description: "Start the sprite again after this long, such as 30m or 8h",
		},
		shutdownTimeoutFlag(),
	)

	return cmd
}

func runSuspend(ctx context.Context, s *session) error {
	wakeAfter, err := wakeAfterMS(ctx)
	if err != nil {
		return err
	}

	shutdownTimeout, err := shutdownTimeoutMS(ctx)
	if err != nil {
		return err
	}

	name, err := s.spriteName(ctx, flag.FirstArg(ctx))
	if err != nil {
		return err
	}

	if err := s.requireSprites2(ctx, name, "suspend"); err != nil {
		return err
	}

	body := map[string]any{}
	if wakeAfter > 0 {
		body["wake_after_ms"] = wakeAfter
	}

	if shutdownTimeout > 0 {
		body["shutdown_timeout_ms"] = shutdownTimeout
	}

	return runLifecycle(ctx, s, lifecycleOp{
		name:      name,
		path:      "suspend",
		verb:      "suspend",
		progress:  "Suspending",
		body:      body,
		done:      []string{"sprite_stopped"},
		wakeAfter: flag.GetDuration(ctx, "wake-after"),
	})
}

// wakeAfterMS returns --wake-after in milliseconds, or 0 when it is not set.
func wakeAfterMS(ctx context.Context) (int64, error) {
	d := flag.GetDuration(ctx, "wake-after")

	switch {
	case d == 0:
		return 0, nil
	case d < time.Millisecond:
		return 0, fmt.Errorf("invalid --wake-after %s: must be positive", d)
	}

	return d.Milliseconds(), nil
}

// maxShutdownTimeout is the longest graceful shutdown the API accepts.
const maxShutdownTimeout = 5 * time.Minute

func shutdownTimeoutFlag() flag.Duration {
	return flag.Duration{
		Name:        "shutdown-timeout",
		Description: "How long the sprite's processes get to exit before they are killed, such as 30s, up to 5m",
	}
}

// shutdownTimeoutMS returns --shutdown-timeout in milliseconds, or 0 when it
// is not set.
func shutdownTimeoutMS(ctx context.Context) (int64, error) {
	if !flag.IsSpecified(ctx, "shutdown-timeout") {
		return 0, nil
	}

	switch d := flag.GetDuration(ctx, "shutdown-timeout"); {
	case d < time.Millisecond:
		return 0, fmt.Errorf("invalid --shutdown-timeout %s: must be positive", d)
	case d > maxShutdownTimeout:
		return 0, fmt.Errorf("invalid --shutdown-timeout %s: must be at most %s", d, maxShutdownTimeout)
	default:
		return d.Milliseconds(), nil
	}
}

// lifecycleOp is a start, stop or suspend request.
type lifecycleOp struct {
	name     string   // the sprite
	path     string   // the endpoint below the sprite
	verb     string   // what the operation is called in messages
	progress string   // the progress message's verb, such as "Starting"
	body     any      // the request
	done     []string // the event types that report the result

	// wakeAfter is when a stopped sprite starts again, if it does.
	wakeAfter time.Duration
}

// lifecycleEvent holds the fields of the lifecycle stream's events.
type lifecycleEvent struct {
	Accepted string `json:"accepted,omitempty"`
	Status   string `json:"status,omitempty"`
	From     string `json:"from,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Mode     string `json:"mode,omitempty"`
}

// lifecycleJSON is a lifecycle command's result as printed by --json.
type lifecycleJSON struct {
	Sprite string `json:"sprite"`
	lifecycleEvent
	WakeAfterMS int64 `json:"wake_after_ms,omitempty"`
}

// runLifecycle sends op and relays its progress until the API reports the
// result, then prints it.
func runLifecycle(ctx context.Context, s *session, op lifecycleOp) error {
	ios := iostreams.FromContext(ctx)
	colorize := ios.ColorScheme()

	jsonOut := jsonOutput(ctx)
	progress := progressOut(ctx)

	fmt.Fprintf(progress, "%s sprite %s...\n", op.progress, colorize.Bold(op.name))

	resp, err := s.apiStream(ctx, http.MethodPost, spritePath(op.name, op.path), op.body)
	if err != nil {
		return fmt.Errorf("failed to %s sprite %s: %w", op.verb, op.name, err)
	}
	defer resp.Body.Close() //nolint:errcheck

	result, err := readLifecycle(progress, resp.Body, op.done)
	if err != nil {
		return fmt.Errorf("failed to %s sprite %s: %w", op.verb, op.name, err)
	}

	if jsonOut {
		return writeJSON(ios.Out, lifecycleJSON{
			Sprite:         op.name,
			lifecycleEvent: *result,
			WakeAfterMS:    op.wakeAfter.Milliseconds(),
		})
	}

	fmt.Fprintf(ios.Out, "%s %s\n", colorize.SuccessIcon(), lifecycleSummary(op, result))

	if op.wakeAfter > 0 {
		fmt.Fprintf(ios.Out, "It will start again in %s.\n", op.wakeAfter)
	}

	return nil
}

// readLifecycle prints each new status in a lifecycle stream to out and
// returns the event that reports the result, one of the types in done.
func readLifecycle(out io.Writer, body io.Reader, done []string) (*lifecycleEvent, error) {
	var (
		result *lifecycleEvent
		last   string
	)

	err := readEvents(body, func(ev *apiEvent) error {
		if ev.Type == "error" {
			return ev.err()
		}

		var fields lifecycleEvent
		if err := ev.decode(&fields); err != nil {
			return err
		}

		for _, t := range done {
			if ev.Type == t {
				result = &fields
			}
		}

		if ev.Type == "sprite_status" && fields.Status != "" && fields.Status != last {
			last = fields.Status
			fmt.Fprintf(out, "  %s\n", fields.Status)
		}

		return nil
	})

	switch {
	case err != nil:
		return nil, err
	case result == nil:
		return nil, errors.New("the Sprites API ended the stream without a result")
	}

	return result, nil
}

// lifecycleSummary describes the result of op in a sentence.
func lifecycleSummary(op lifecycleOp, result *lifecycleEvent) string {
	switch {
	case op.path == "start" && result.From != "" && result.Reason != "":
		return fmt.Sprintf("Sprite %s is running (booted from %s: its memory could not be restored, %s)", op.name, strings.ReplaceAll(result.From, "_", " "), result.Reason)
	case op.path == "start" && result.From != "":
		return fmt.Sprintf("Sprite %s is running (from %s)", op.name, strings.ReplaceAll(result.From, "_", " "))
	case op.path == "start":
		return fmt.Sprintf("Sprite %s is running", op.name)
	case result.Reason != "" && result.Status != "":
		return fmt.Sprintf("Sprite %s is %s: it could not be suspended (%s)", op.name, strings.ReplaceAll(result.Status, "_", " "), result.Reason)
	case result.Status != "":
		return fmt.Sprintf("Sprite %s is %s", op.name, strings.ReplaceAll(result.Status, "_", " "))
	default:
		return fmt.Sprintf("Sprite %s stopped", op.name)
	}
}

func newKeepAwake() *cobra.Command {
	const (
		short = "Keep a sprite awake, release it to idle, or show its hold"

		long = `Hold a sprite awake through work that no exec, console or connection
covers, such as a long build started in the background. --for starts the
sprite if needed and holds it for up to an hour, replacing any earlier hold;
renew it before it ends. --release ends the hold, and the sprite then idles
as usual. Stopping the sprite also ends it.

Without --for or --release, this command shows the current hold, if there is
one, and the sprite's idle policy.
`
	)

	cmd := newCommand("keep-awake [flags] [sprite-name]", short, long, runKeepAwake)
	setSpriteArgs(cmd, spriteArgsName)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = `  fly sprites keep-awake my-sprite --for 30m
  fly sprites keep-awake my-sprite
  fly sprites keep-awake --release`

	flag.Add(cmd,
		flag.JSONOutput(),
		flag.Duration{
			Name:        "for",
			Description: "Keep the sprite awake for this long, up to 1h",
		},
		flag.Bool{
			Name:        "release",
			Description: "End the hold so the sprite idles as usual",
		},
	)

	return cmd
}

// keepAwakeLease is the API's description of a sprite's keep-awake hold.
type keepAwakeLease struct {
	AutoIdle         bool   `json:"auto_idle"`
	IdleTimeoutMS    int64  `json:"idle_timeout_ms"`
	KeepAwakeUntilMS *int64 `json:"keep_awake_until_ms"`
	MaxKeepAwakeMS   int64  `json:"max_keep_awake_ms"`
}

// maxKeepAwake is the longest hold the API grants (max_keep_awake_ms).
const maxKeepAwake = time.Hour

func runKeepAwake(ctx context.Context, s *session) error {
	ios := iostreams.FromContext(ctx)
	colorize := ios.ColorScheme()

	var (
		duration = flag.GetDuration(ctx, "for")
		release  = flag.GetBool(ctx, "release")
	)

	show := !flag.IsSpecified(ctx, "for") && !release

	switch {
	case duration != 0 && release:
		return errors.New("--for and --release cannot be combined")
	case !show && !release && (duration < time.Second || duration > maxKeepAwake):
		return fmt.Errorf("invalid --for %s: must be from 1s to 1h, the longest hold the API grants", duration)
	}

	name, err := s.spriteName(ctx, flag.FirstArg(ctx))
	if err != nil {
		return err
	}

	if err := s.requireSprites2(ctx, name, "keep-awake"); err != nil {
		return err
	}

	method, body := http.MethodPost, any(map[string]any{"duration_ms": duration.Milliseconds()})
	switch {
	case release:
		method, body = http.MethodDelete, nil
	case show:
		method, body = http.MethodGet, nil
	}

	resp, err := s.apiCall(ctx, method, spritePath(name, "keep-awake"), body)
	if err != nil {
		if show {
			return fmt.Errorf("failed to read the keep-awake hold on sprite %s: %w", name, err)
		}

		return fmt.Errorf("failed to update the keep-awake hold on sprite %s: %w", name, err)
	}
	defer resp.Body.Close() //nolint:errcheck

	var lease keepAwakeLease
	if err := json.NewDecoder(resp.Body).Decode(&lease); err != nil {
		return fmt.Errorf("failed to read the keep-awake hold on sprite %s: %w", name, err)
	}

	if jsonOutput(ctx) {
		return writeJSON(ios.Out, struct {
			Sprite string `json:"sprite"`
			keepAwakeLease
		}{name, lease})
	}

	idle := "it stays running until you stop it"
	if lease.AutoIdle {
		idle = fmt.Sprintf("it goes idle after %s without activity", time.Duration(lease.IdleTimeoutMS)*time.Millisecond)
	}

	// Showing the hold changes nothing, so it gets no success mark.
	mark := colorize.SuccessIcon() + " "
	if show {
		mark = ""
	}

	switch {
	case lease.KeepAwakeUntilMS == nil && show:
		fmt.Fprintf(ios.Out, "Sprite %s has no keep-awake hold: %s\n", colorize.Bold(name), idle)

		return nil
	case lease.KeepAwakeUntilMS == nil:
		fmt.Fprintf(ios.Out, "%sReleased sprite %s: %s\n", mark, colorize.Bold(name), idle)

		return nil
	}

	until := time.UnixMilli(*lease.KeepAwakeUntilMS)
	fmt.Fprintf(ios.Out, "%sSprite %s stays awake until %s (in %s); after that %s\n",
		mark, colorize.Bold(name), until.Local().Format(time.Kitchen),
		time.Until(until).Round(time.Second), idle)

	if lease.MaxKeepAwakeMS > 0 {
		fmt.Fprintf(ios.Out, "Renew before then; one hold lasts at most %s.\n", time.Duration(lease.MaxKeepAwakeMS)*time.Millisecond)
	}

	return nil
}
