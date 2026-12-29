package sprites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/iostreams"
)

// maxLogFollow is the longest the API holds one log stream open. Following
// for longer reconnects when it ends.
const maxLogFollow = time.Hour

func newLogs() *cobra.Command {
	const (
		short = "View a sprite's logs"

		long = `Show the output of a sprite and its services, starting with recent lines.
The command keeps streaming new lines until you interrupt it (Ctrl-C); with
--no-tail it prints the recent lines and exits.

--service shows one service's output. --json prints each line as a JSON
object.
`
	)

	cmd := newCommand("logs [flags] [sprite-name]", short, long, runLogs)
	setSpriteArgs(cmd, spriteArgsName)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = `  fly sprites logs my-sprite
  fly sprites logs --service web
  fly sprites logs --no-tail --json`

	flag.Add(cmd,
		flag.JSONOutput(),
		flag.String{
			Name:        "service",
			Description: "Only show this service's output",
		},
		noTailFlag(),
	)

	return cmd
}

// noTailFlag is --no-tail, as on 'fly logs'. --no-follow, its name on the
// Sprites SSH control plane, is a hidden alias.
func noTailFlag() flag.Bool {
	return flag.Bool{
		Name:        "no-tail",
		Shorthand:   "n",
		Description: "Print the recent lines and exit instead of streaming new ones",
		Aliases:     []string{"no-follow"},
	}
}

func runLogs(ctx context.Context, s *session) error {
	name, err := s.spriteName(ctx, flag.FirstArg(ctx))
	if err != nil {
		return err
	}

	if err := s.requireSprites2(ctx, name, "logs"); err != nil {
		return err
	}

	ctx = withSprites2API(ctx)

	query := url.Values{}
	if service := flag.GetString(ctx, "service"); service != "" {
		// The API answers a service it doesn't know with no lines, which
		// would look like a quiet service.
		if err := requireService(ctx, s, name, service); err != nil {
			return err
		}

		query.Set("service", service)
	}

	return streamLogs(ctx, s, spritePath(name, "logs"), query)
}

// requireService returns an error unless sprite name has the service.
func requireService(ctx context.Context, s *session, name, service string) error {
	var reply struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := s.getJSON(ctx, spritePath(name, "services"), &reply); err != nil {
		return fmt.Errorf("failed to list services: %w", err)
	}

	if _, ok := reply.Data[service]; !ok {
		return flyerr.WithSuggestion(
			fmt.Errorf("sprite %s has no service named %s", name, service),
			fmt.Sprintf("List its services with 'fly sprites services list %s'.", name),
		)
	}

	return nil
}

// logLine is one line of output in a log stream.
type logLine struct {
	AtMS    int64  `json:"at_ms"`
	Data    string `json:"data"`
	Service string `json:"service"`
	Stream  string `json:"stream"`
}

// streamLogs prints the log stream at path. Unless --no-tail is set it
// follows new lines, reconnecting each time the API ends a follow, until the
// command is interrupted.
func streamLogs(ctx context.Context, s *session, path string, query url.Values) error {
	ios := iostreams.FromContext(ctx)

	var (
		follow  = !flag.GetBool(ctx, "no-tail")
		jsonOut = jsonOutput(ctx)

		// last is the time of the newest line printed, and atLast counts
		// the lines printed at that time. A reconnected stream starts with
		// recent lines again: those before last were printed already, and
		// so were those at last that atLast holds, but another line can
		// share that millisecond.
		last   int64
		atLast = map[logLine]int{}
	)

	if follow {
		query.Set("follow", "true")
		query.Set("timeout_ms", strconv.FormatInt(maxLogFollow.Milliseconds(), 10))
	}

	if len(query) > 0 {
		path += "?" + query.Encode()
	}

	for {
		skipBefore, skip := last, maps.Clone(atLast)

		status, err := readLogStream(ctx, s, path, func(line *logLine, raw []byte) {
			switch {
			case line.AtMS < skipBefore:
				return
			case line.AtMS == skipBefore && skip[*line] > 0:
				skip[*line]--
				return
			case line.AtMS > last:
				last = line.AtMS
				clear(atLast)
			}

			if line.AtMS == last {
				atLast[*line]++
			}

			if jsonOut {
				fmt.Fprintf(ios.Out, "%s\n", raw)
			} else {
				printLogLine(ios.Out, line)
			}
		})

		switch {
		case ctx.Err() != nil:
			// Interrupted, which is how a follow ends.
			return nil
		case err != nil:
			return err
		case follow && status == "timeout":
			continue
		case status == "":
			return errors.New("the Sprites API ended the log stream early")
		default:
			return nil
		}
	}
}

// readLogStream reads one log stream, calling fn with each line, and returns
// the status the stream ended with: "complete", or "timeout" when a follow
// ran out of time.
func readLogStream(ctx context.Context, s *session, path string, fn func(*logLine, []byte)) (string, error) {
	resp, err := s.apiStream(ctx, http.MethodGet, path, nil)
	if err != nil {
		return "", fmt.Errorf("failed to read logs: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	var status string

	err = readEvents(resp.Body, func(ev *apiEvent) error {
		switch ev.Type {
		case "error":
			return ev.err()
		case "logs_status":
			var fields struct {
				Status string `json:"status"`
			}
			if err := ev.decode(&fields); err != nil {
				return err
			}

			if fields.Status != "following" {
				status = fields.Status
			}
		case "log":
			var line logLine
			if err := ev.decode(&line); err != nil {
				return err
			}

			fn(&line, ev.Raw)
		}

		return nil
	})
	if err != nil {
		return "", fmt.Errorf("failed to read logs: %w", err)
	}

	return status, nil
}

// printLogLine writes a log line as text: its time, its service, if any, and
// the output.
func printLogLine(w io.Writer, line *logLine) {
	var b strings.Builder

	if line.AtMS > 0 {
		b.WriteString(time.UnixMilli(line.AtMS).UTC().Format(time.RFC3339))
		b.WriteString(" ")
	}

	if line.Service != "" {
		b.WriteString("[" + line.Service + "] ")
	}

	b.WriteString(strings.TrimRight(line.Data, "\r\n"))

	fmt.Fprintln(w, b.String())
}
