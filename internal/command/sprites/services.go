package sprites

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

func newServices() *cobra.Command {
	const (
		short = "Manage a sprite's services"

		long = `List, inspect, register, unregister, start, stop and restart the services a
sprite runs, and read their output. A service is a named process the sprite keeps running, an
endpoint it listens on, or both.
`
	)

	cmd := command.New("services", short, long, nil)
	cmd.Aliases = []string{"service"}

	cmd.AddCommand(
		newServicesList(),
		newServicesStatus(),
		newServicesRegister(),
		newServicesUnregister(),
		newServiceControl("start", "Start a service", "Started"),
		newServiceControl("stop", "Stop a service", "Stopped"),
		newServiceControl("restart", "Restart a service", "Restarted"),
		newServicesLogs(),
	)

	return cmd
}

// serviceArgs returns the sprite and service named by a services command's
// arguments, [sprite-name] <service>.
func serviceArgs(ctx context.Context, s *session) (sprite, service string, err error) {
	args := flag.Args(ctx)

	var spriteArg string
	if len(args) == 2 {
		spriteArg = args[0]
	}

	sprite, err = s.spriteName(ctx, spriteArg)

	return sprite, args[len(args)-1], err
}

func newServicesList() *cobra.Command {
	const (
		short = "List a sprite's services"

		long = `List the services defined for a sprite, with the port and protocol each
listens on, the public URL of each HTTP service, the command it runs, whether it
should be running, and its restart policy. Use 'fly sprites services status' for
whether one is running now.
`
	)

	cmd := newCommand("list [flags] [sprite-name]", short, long, runServicesList)
	setSpriteArgs(cmd, spriteArgsName)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Aliases = []string{"ls"}
	cmd.Example = `  fly sprites services list my-sprite
  fly sprites services list --json`

	flag.Add(cmd, flag.JSONOutput())

	return cmd
}

// serviceInfo holds the fields of a service the commands print as text.
type serviceInfo struct {
	Description  *string `json:"description"`
	DesiredState string  `json:"desired_state"`
	Restart      string  `json:"restart"`
	PublicURL    string  `json:"public_url"`
	Endpoint     *struct {
		Port     int    `json:"port"`
		Protocol string `json:"protocol"`
	} `json:"endpoint"`
	Process *struct {
		Argv  []string `json:"argv"`
		Shell *string  `json:"shell"`
	} `json:"process"`
	Runtime map[string]any `json:"runtime"`
}

// endpoint describes where the service listens, such as "8080/http".
func (svc *serviceInfo) endpoint() string {
	if svc.Endpoint == nil || svc.Endpoint.Port == 0 {
		return ""
	}

	return strconv.Itoa(svc.Endpoint.Port) + "/" + svc.Endpoint.Protocol
}

// desiredState is the state the service is meant to be in. The runtime's,
// set by 'services start' and 'stop', wins over the stored definition's.
func (svc *serviceInfo) desiredState() string {
	if v, ok := svc.Runtime["desired_state"].(string); ok && v != "" {
		return v
	}

	return svc.DesiredState
}

// command describes what the service runs.
func (svc *serviceInfo) command() string {
	switch {
	case svc.Process == nil:
		return ""
	case svc.Process.Shell != nil:
		return *svc.Process.Shell
	default:
		return strings.Join(svc.Process.Argv, " ")
	}
}

func runServicesList(ctx context.Context, s *session) error {
	ios := iostreams.FromContext(ctx)

	name, err := s.spriteName(ctx, flag.FirstArg(ctx))
	if err != nil {
		return err
	}

	if err := s.requireSprites2(ctx, name, "services"); err != nil {
		return err
	}

	ctx = withSprites2API(ctx)

	var reply struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := s.getJSON(ctx, spritePath(name, "services"), &reply); err != nil {
		return fmt.Errorf("failed to list services: %w", err)
	}

	if jsonOutput(ctx) {
		services := reply.Data
		if services == nil {
			services = map[string]json.RawMessage{}
		}

		return writeJSON(ios.Out, struct {
			Sprite   string                     `json:"sprite"`
			Services map[string]json.RawMessage `json:"services"`
		}{name, services})
	}

	if len(reply.Data) == 0 {
		fmt.Fprintf(ios.Out, "Sprite %s has no services\n", name)

		return nil
	}

	names := make([]string, 0, len(reply.Data))
	for n := range reply.Data {
		names = append(names, n)
	}
	slices.Sort(names)

	rows := make([][]string, 0, len(names))
	for _, n := range names {
		var svc serviceInfo
		if err := json.Unmarshal(reply.Data[n], &svc); err != nil {
			return fmt.Errorf("failed to read service %s: %w", n, err)
		}

		rows = append(rows, []string{n, svc.endpoint(), svc.PublicURL, shorten(svc.command(), listCommandWidth), svc.desiredState(), svc.Restart})
	}

	return render.Table(ios.Out, "", rows, "Name", "Endpoint", "Public URL", "Command", "Desired", "Restart")
}

// listCommandWidth is the most of a service's command 'services list'
// shows. A long command, such as an inline script, would otherwise widen
// every row past the terminal; 'services status' shows it in full.
const listCommandWidth = 40

// shorten cuts s to at most n characters, ending it with "…" when it was
// longer.
func shorten(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}

	return string(r[:n-1]) + "…"
}

func newServicesStatus() *cobra.Command {
	const (
		short = "Show a service's definition and whether it is running"

		long = `Show one service: its description, endpoint, command, desired state and
restart policy, and its runtime state, including whether it is running and its
last error. A sprite that is not running reports the service as not running
without being woken.
`
	)

	cmd := newCommand("status [flags] [sprite-name] <service>", short, long, runServicesStatus)
	setSpriteArgs(cmd, spriteArgsBeforeLast)
	cmd.Args = cobra.RangeArgs(1, 2)
	cmd.Aliases = []string{"show"}
	cmd.Example = `  fly sprites services status web
  fly sprites services status my-sprite web --json`

	flag.Add(cmd, flag.JSONOutput())

	return cmd
}

func runServicesStatus(ctx context.Context, s *session) error {
	ios := iostreams.FromContext(ctx)

	name, service, err := serviceArgs(ctx, s)
	if err != nil {
		return err
	}

	if err := s.requireSprites2(ctx, name, "services"); err != nil {
		return err
	}

	ctx = withSprites2API(ctx)

	var reply struct {
		Data json.RawMessage `json:"data"`
	}
	if err := s.getJSON(ctx, spritePath(name, "services/"+url.PathEscape(service)), &reply); err != nil {
		return fmt.Errorf("failed to get service %s: %w", service, err)
	}

	if jsonOutput(ctx) {
		return writeJSON(ios.Out, struct {
			Sprite  string          `json:"sprite"`
			Service string          `json:"service"`
			Data    json.RawMessage `json:"data"`
		}{name, service, reply.Data})
	}

	var svc serviceInfo
	if err := json.Unmarshal(reply.Data, &svc); err != nil {
		return fmt.Errorf("failed to read service %s: %w", service, err)
	}

	field := func(label, value string) {
		if value != "" {
			fmt.Fprintf(ios.Out, "%-20s %s\n", label+":", value)
		}
	}

	field("Name", service)
	if svc.Description != nil {
		field("Description", *svc.Description)
	}
	field("Endpoint", svc.endpoint())
	field("Command", svc.command())
	field("Desired state", svc.desiredState())
	field("Restart", svc.Restart)
	field("Public URL", svc.PublicURL)

	// A service with only an endpoint, such as the default http service,
	// has no process of its own to be running or stopped: it reaches
	// whatever listens on its port.
	if svc.Process == nil && svc.Endpoint != nil && svc.Endpoint.Port != 0 {
		field("Process", fmt.Sprintf("none (serves whatever listens on port %d)", svc.Endpoint.Port))

		return nil
	}

	running := "no"
	if r, _ := svc.Runtime["running"].(bool); r {
		running = "yes"
	}
	field("Running", running)

	// The runtime state comes from inside the sprite, so print whatever
	// else it reports, such as the process ID or the last error, leaving out
	// empty values and what was already shown.
	keys := make([]string, 0, len(svc.Runtime))
	for k, v := range svc.Runtime {
		switch k {
		case "", "running", "desired_state", "restart":
			continue
		}

		if v != nil {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)

	for _, k := range keys {
		field(strings.ToUpper(k[:1])+strings.ReplaceAll(k[1:], "_", " "), fmt.Sprint(svc.Runtime[k]))
	}

	return nil
}

// newServiceControl builds 'services start', 'stop' or 'restart'.
func newServiceControl(action, short, done string) *cobra.Command {
	long := short + ` in a sprite, starting the sprite first if it is not running.
The command waits until the service has been told to ` + action + ` and reports the
result.
`

	cmd := newCommand(action+" [flags] [sprite-name] <service>", short, long, func(ctx context.Context, s *session) error {
		return runServiceControl(ctx, s, action, done)
	})
	setSpriteArgs(cmd, spriteArgsBeforeLast)
	cmd.Args = cobra.RangeArgs(1, 2)
	cmd.Example = fmt.Sprintf(`  fly sprites services %s web
  fly sprites services %s my-sprite web --json`, action, action)

	flag.Add(cmd, flag.Yes(), flag.JSONOutput())

	return cmd
}

func runServiceControl(ctx context.Context, s *session, action, done string) error {
	ios := iostreams.FromContext(ctx)
	colorize := ios.ColorScheme()

	name, service, err := serviceArgs(ctx, s)
	if err != nil {
		return err
	}

	if err := s.requireSprites2(ctx, name, "services"); err != nil {
		return err
	}

	ctx = withSprites2API(ctx)

	resp, err := s.apiStream(ctx, http.MethodPost, spritePath(name, "services/"+url.PathEscape(service)+"/"+action), nil)
	if err != nil {
		return fmt.Errorf("failed to %s service %s: %w", action, service, err)
	}
	defer resp.Body.Close() //nolint:errcheck

	var result json.RawMessage

	err = readEvents(resp.Body, func(ev *apiEvent) error {
		switch ev.Type {
		case "error":
			return ev.err()
		case "service":
			var fields struct {
				Result json.RawMessage `json:"result"`
			}
			if err := ev.decode(&fields); err != nil {
				return err
			}

			result = fields.Result
			if result == nil {
				result = json.RawMessage("null")
			}
		}

		return nil
	})

	switch {
	case err != nil:
		return fmt.Errorf("failed to %s service %s: %w", action, service, err)
	case result == nil:
		return fmt.Errorf("failed to %s service %s: the Sprites API ended the stream without a result", action, service)
	}

	if jsonOutput(ctx) {
		return writeJSON(ios.Out, struct {
			Sprite  string          `json:"sprite"`
			Service string          `json:"service"`
			Action  string          `json:"action"`
			Result  json.RawMessage `json:"result"`
		}{name, service, action, result})
	}

	fmt.Fprintf(ios.Out, "%s %s service %s on sprite %s\n", colorize.SuccessIcon(), done, colorize.Bold(service), colorize.Bold(name))

	return nil
}

func newServicesLogs() *cobra.Command {
	const (
		short = "View a service's logs"

		long = `Show a service's output, starting with recent lines. The command keeps
streaming new lines until you interrupt it (Ctrl-C); with --no-tail it prints
the recent lines and exits. --json prints each line as a JSON object.
`
	)

	cmd := newCommand("logs [flags] [sprite-name] <service>", short, long, runServicesLogs)
	setSpriteArgs(cmd, spriteArgsBeforeLast)
	cmd.Args = cobra.RangeArgs(1, 2)
	cmd.Example = `  fly sprites services logs web
  fly sprites services logs my-sprite web --no-tail`

	flag.Add(cmd, flag.JSONOutput(), noTailFlag())

	return cmd
}

func runServicesLogs(ctx context.Context, s *session) error {
	name, service, err := serviceArgs(ctx, s)
	if err != nil {
		return err
	}

	if err := s.requireSprites2(ctx, name, "services"); err != nil {
		return err
	}

	ctx = withSprites2API(ctx)

	return streamLogs(ctx, s, spritePath(name, "services/"+url.PathEscape(service)+"/logs"), url.Values{})
}
