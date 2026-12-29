package sprites

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/iostreams"
)

// urlServiceName is the service the sprite's URL routes to.
const urlServiceName = "http"

// maxStopGrace is the longest stop grace the API accepts for a service.
const maxStopGrace = 20 * time.Second

// registerAttributeFlags are the flags that describe a service, which -f
// replaces.
var registerAttributeFlags = []string{
	"port", "protocol", "description", "cmd", "cwd", "env", "restart", "state",
	"stop-signal", "stop-grace", "needs",
}

func newServicesRegister() *cobra.Command {
	const (
		short = "Register a service, replacing one of the same name"

		long = `Define a service in a sprite: a process the sprite keeps running, an
endpoint it listens on, or both. A service of the same name is replaced; the
sprite's other services are kept.

Give the command after --, as arguments, or as one shell string with --cmd.
--port with --protocol (http, the default, or tcp) makes it an endpoint. The
service named "http" is the one the sprite's URL routes to.

-f reads the whole service as JSON, in the API's SERVICE shape, from a file or
from stdin with "-". It cannot be combined with the other service flags.
`
	)

	cmd := newCommand("register [flags] [sprite-name] <service> [-- <command> [args...]]", short, long, runServicesRegister)
	setSpriteArgs(cmd, spriteArgsBeforeLast)
	setCommandAfterDash(cmd)
	cmd.Args = func(cmd *cobra.Command, args []string) error {
		n := cmd.ArgsLenAtDash()
		if n < 0 {
			n = len(args)
		}

		if n < 1 || n > 2 {
			return fmt.Errorf("expected [sprite-name] <service> before the command, got %d arguments", n)
		}

		return nil
	}
	cmd.Example = `  fly sprites services register http --port 8080 -- python3 -m http.server 8080
  fly sprites services register my-sprite worker --cmd "bin/worker --queue jobs" --restart on-failure
  fly sprites services register db --port 5432 --protocol tcp --env PGDATA=/data -- postgres
  fly sprites services register web -f service.json
  cat service.json | fly sprites services register web -f -`

	flag.Add(cmd,
		flag.JSONOutput(),
		flag.Int{
			Name:        "port",
			Description: "The port the service listens on, which makes it an endpoint",
		},
		flag.String{
			Name:        "protocol",
			Description: "The endpoint's protocol: http (the default) or tcp",
		},
		flag.String{
			Name:        "description",
			Description: "What the service is for",
		},
		flag.String{
			Name:        "cmd",
			Description: "The command as one shell string, instead of arguments after --",
		},
		flag.String{
			Name:        "cwd",
			Description: "The command's working directory",
		},
		flag.StringArray{
			Name:        "env",
			Shorthand:   "e",
			Description: "An environment variable for the command as KEY=value (can be repeated)",
		},
		flag.String{
			Name:        "restart",
			Description: "When the command is restarted: always (the default), on-failure or never",
		},
		flag.String{
			Name:        "state",
			Description: "Whether the service should be running (the default) or stopped",
		},
		flag.String{
			Name:        "stop-signal",
			Description: "The signal that stops the command, such as TERM (the default) or INT",
		},
		flag.Duration{
			Name:        "stop-grace",
			Description: "How long the command gets to exit after the stop signal before it is killed, up to 20s",
		},
		flag.StringSlice{
			Name:        "needs",
			Description: "A service that must be running before this one starts (can be repeated or comma-separated)",
		},
		flag.String{
			Name:        "file",
			Shorthand:   "f",
			Description: `Read the service as JSON from this file, or from stdin with "-"`,
		},
	)

	return cmd
}

// registerArgs splits a register command's arguments into the sprite, the
// service, and the command after --.
func registerArgs(ctx context.Context, s *session) (sprite, service string, argv []string, err error) {
	fs := flag.FromContext(ctx)
	args := fs.Args()

	n := fs.ArgsLenAtDash()
	if n < 0 {
		n = len(args)
	}

	names, argv := args[:n], args[n:]
	if len(names) == 0 {
		return "", "", nil, errors.New("a service name is required")
	}

	var spriteArg string
	if len(names) == 2 {
		spriteArg = names[0]
	}

	sprite, err = s.spriteName(ctx, spriteArg)

	return sprite, names[len(names)-1], argv, err
}

func runServicesRegister(ctx context.Context, s *session) error {
	ios := iostreams.FromContext(ctx)
	colorize := ios.ColorScheme()

	name, service, argv, err := registerArgs(ctx, s)
	if err != nil {
		return err
	}

	var body any

	if file := flag.GetString(ctx, "file"); file != "" {
		if body, err = serviceFromFile(ctx, file, argv); err != nil {
			return err
		}
	} else {
		if body, err = serviceFromFlags(ctx, argv); err != nil {
			return err
		}
	}

	if err := s.requireSprites2(ctx, name, "services"); err != nil {
		return err
	}

	ctx = withSprites2API(ctx)

	path := spritePath(name, "services/"+url.PathEscape(service))

	resp, err := s.apiStream(ctx, http.MethodPut, path, body)
	if err != nil {
		return fmt.Errorf("failed to register service %s: %w", service, err)
	}
	defer resp.Body.Close() //nolint:errcheck

	registered, err := readServiceUpdate(resp.Body, service)
	if err != nil {
		return fmt.Errorf("failed to register service %s: %w", service, err)
	}

	if jsonOutput(ctx) {
		return writeJSON(ios.Out, struct {
			Sprite  string          `json:"sprite"`
			Service string          `json:"service"`
			Data    json.RawMessage `json:"data"`
		}{name, service, registered})
	}

	fmt.Fprintf(ios.Out, "%s Registered service %s on sprite %s\n", colorize.SuccessIcon(), colorize.Bold(service), colorize.Bold(name))

	return nil
}

// serviceFromFile reads a service definition given with -f, which replaces
// every other way of describing one.
func serviceFromFile(ctx context.Context, file string, argv []string) (json.RawMessage, error) {
	var mixed []string
	for _, f := range registerAttributeFlags {
		if flag.IsSpecified(ctx, f) {
			mixed = append(mixed, "--"+f)
		}
	}

	if len(argv) > 0 {
		mixed = append(mixed, "a command after --")
	}

	if len(mixed) > 0 {
		return nil, fmt.Errorf("-f cannot be combined with %s: put everything in the JSON", strings.Join(mixed, ", "))
	}

	var (
		data []byte
		err  error
	)

	if file == "-" {
		data, err = io.ReadAll(iostreams.FromContext(ctx).In)
	} else {
		data, err = os.ReadFile(file)
	}

	if err != nil {
		return nil, fmt.Errorf("failed to read the service from %s: %w", file, err)
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return nil, fmt.Errorf("failed to read the service from %s: expected a JSON object", file)
	}

	return bytes.TrimSpace(data), nil
}

// serviceFromFlags builds a service definition from the command line, the way
// 'sprite service register' over SSH does.
func serviceFromFlags(ctx context.Context, argv []string) (map[string]any, error) {
	var (
		port     = flag.GetInt(ctx, "port")
		protocol = flag.GetString(ctx, "protocol")
		shell    = flag.GetString(ctx, "cmd")
		cwd      = flag.GetString(ctx, "cwd")
		env      = flag.GetStringArray(ctx, "env")
		restart  = flag.GetString(ctx, "restart")
		state    = flag.GetString(ctx, "state")
	)

	service := map[string]any{}

	switch {
	case flag.IsSpecified(ctx, "port") && (port < 1 || port > 65535):
		return nil, fmt.Errorf("invalid --port %d: must be between 1 and 65535", port)
	case protocol != "" && protocol != "http" && protocol != "tcp":
		return nil, fmt.Errorf("invalid --protocol %q: must be http or tcp", protocol)
	case protocol != "" && !flag.IsSpecified(ctx, "port"):
		return nil, errors.New("--protocol needs --port")
	case restart != "" && !slices.Contains([]string{"always", "on-failure", "never"}, restart):
		return nil, fmt.Errorf("invalid --restart %q: must be always, on-failure or never", restart)
	case state != "" && state != "running" && state != "stopped":
		return nil, fmt.Errorf("invalid --state %q: must be running or stopped", state)
	case shell != "" && len(argv) > 0:
		return nil, errors.New("give the command either with --cmd or after --, not both")
	case shell == "" && len(argv) == 0 && (cwd != "" || len(env) > 0):
		return nil, errors.New("--cwd and --env need a command, given with --cmd or after --")
	}

	if flag.IsSpecified(ctx, "port") {
		if protocol == "" {
			protocol = "http"
		}

		service["endpoint"] = map[string]any{"port": port, "protocol": protocol}
	}

	if shell != "" || len(argv) > 0 {
		process := map[string]any{}
		if shell != "" {
			process["shell"] = shell
		} else {
			process["argv"] = argv
		}

		if cwd != "" {
			process["cwd"] = cwd
		}

		if len(env) > 0 {
			vars := make(map[string]string, len(env))
			for _, pair := range env {
				key, value, ok := strings.Cut(pair, "=")
				if !ok || key == "" {
					return nil, fmt.Errorf("invalid --env %q: expected KEY=value", pair)
				}

				vars[key] = value
			}

			process["env"] = vars
		}

		service["process"] = process
	}

	if len(service) == 0 {
		return nil, errors.New("nothing to register: give the service a command (--cmd or after --), a --port, or both, or read it from JSON with -f")
	}

	if flag.IsSpecified(ctx, "description") {
		service["description"] = flag.GetString(ctx, "description")
	}

	if restart != "" {
		service["restart"] = restart
	}

	if state != "" {
		service["desired_state"] = state
	}

	if signal := flag.GetString(ctx, "stop-signal"); signal != "" {
		service["stop_signal"] = signal
	}

	if flag.IsSpecified(ctx, "stop-grace") {
		grace := flag.GetDuration(ctx, "stop-grace")
		if grace < 0 || grace > maxStopGrace {
			return nil, fmt.Errorf("invalid --stop-grace %s: must be between 0s and %s", grace, maxStopGrace)
		}

		service["stop_grace_ms"] = grace.Milliseconds()
	}

	if needs := flag.GetStringSlice(ctx, "needs"); len(needs) > 0 {
		service["needs"] = needs
	}

	return service, nil
}

// readServiceUpdate reads the stream a register or unregister request
// answers with, and returns the service as the updated sprite describes it,
// or null when it does not.
func readServiceUpdate(body io.Reader, service string) (json.RawMessage, error) {
	var (
		result json.RawMessage
		done   bool
	)

	err := readEvents(body, func(ev *apiEvent) error {
		switch ev.Type {
		case "error":
			return ev.err()
		case "sprite":
			done = true

			var sprite struct {
				Services map[string]json.RawMessage `json:"services"`
			}
			if ev.decode(&sprite) == nil {
				result = sprite.Services[strings.ToLower(service)]
			}
		}

		return nil
	})

	switch {
	case err != nil:
		return nil, err
	case !done:
		return nil, errors.New("the Sprites API ended the stream without a result")
	case result == nil:
		result = json.RawMessage("null")
	}

	return result, nil
}

func newServicesUnregister() *cobra.Command {
	const (
		short = "Remove a service from a sprite"

		long = `Remove a service's definition from a sprite, stopping its command. The
sprite's other services are kept. Asks for confirmation unless --yes is set.

The "http" service routes the sprite's URL and cannot be removed; change it
with 'fly sprites services register <sprite> http ...' instead.
`
	)

	cmd := newCommand("unregister [flags] [sprite-name] <service>", short, long, runServicesUnregister)
	setSpriteArgs(cmd, spriteArgsBeforeLast)
	cmd.Args = cobra.RangeArgs(1, 2)
	cmd.Aliases = []string{"remove", "rm"}
	cmd.Example = `  fly sprites services unregister worker
  fly sprites services unregister my-sprite worker --yes`

	flag.Add(cmd, flag.Yes(), flag.JSONOutput())

	return cmd
}

func runServicesUnregister(ctx context.Context, s *session) error {
	ios := iostreams.FromContext(ctx)
	colorize := ios.ColorScheme()

	name, service, err := serviceArgs(ctx, s)
	if err != nil {
		return err
	}

	if strings.EqualFold(service, urlServiceName) {
		return fmt.Errorf("the %q service routes the URL of sprite %s and cannot be unregistered; change it with 'fly sprites services register %s %s ...'", urlServiceName, name, name, urlServiceName)
	}

	if err := s.requireSprites2(ctx, name, "services"); err != nil {
		return err
	}

	ctx = withSprites2API(ctx)

	if !flag.GetYes(ctx) {
		msg := fmt.Sprintf("Unregister service %s from sprite %s?", service, name)

		switch confirmed, err := confirm(ctx, msg, "unregistering a service"); {
		case err != nil:
			return err
		case !confirmed:
			printCancelled(ctx)
			return nil
		}
	}

	resp, err := s.apiCall(ctx, http.MethodDelete, spritePath(name, "services/"+url.PathEscape(service)), nil)
	if err != nil {
		return fmt.Errorf("failed to unregister service %s: %w", service, err)
	}
	defer resp.Body.Close() //nolint:errcheck

	// The API answers 204 with no body; an older one streamed the updated
	// sprite instead.
	if resp.StatusCode != http.StatusNoContent {
		if _, err := readServiceUpdate(resp.Body, service); err != nil {
			return fmt.Errorf("failed to unregister service %s: %w", service, err)
		}
	}

	if jsonOutput(ctx) {
		return writeJSON(ios.Out, struct {
			Sprite       string `json:"sprite"`
			Service      string `json:"service"`
			Unregistered bool   `json:"unregistered"`
		}{name, service, true})
	}

	fmt.Fprintf(ios.Out, "%s Unregistered service %s from sprite %s\n", colorize.SuccessIcon(), colorize.Bold(service), colorize.Bold(name))

	return nil
}
