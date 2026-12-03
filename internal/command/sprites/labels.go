package sprites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/iostreams"
)

func newLabels() *cobra.Command {
	const (
		short = "Add or remove a label on sprites"

		long = `Add a label to, or remove one from, one or more sprites. Each sprite changes on
its own: one that fails, for example because it does not exist, is reported
and the rest still change. The command exits non-zero when any failed.

Labels decide which service grants, connectors and tokens cover a sprite.
To see a sprite's labels, run 'fly sprites info'.
`
	)

	cmd := command.New("labels", short, long, nil)
	cmd.Aliases = []string{"label"}

	cmd.AddCommand(
		newLabelsChange("add", "Add a label to sprites"),
		newLabelsChange("remove", "Remove a label from sprites"),
	)

	return cmd
}

func newLabelsChange(action, short string) *cobra.Command {
	long := short + `. Each sprite changes on its own; the command reports each
and exits non-zero when any failed.
`

	cmd := newOrgCommand(action+" [flags] <label> <sprite-name>...", short, long, func(ctx context.Context, s *session) error {
		return runLabels(ctx, s, action)
	})
	cmd.Args = cobra.MinimumNArgs(2)
	cmd.Example = fmt.Sprintf(`  fly sprites labels %s env:dev my-sprite
  fly sprites labels %s team-a web-1 web-2 web-3 --json`, action, action)

	if action == "remove" {
		cmd.Aliases = []string{"rm"}
	}

	flag.Add(cmd, flag.YesNoop(), flag.JSONOutput())

	return cmd
}

// labelResult is the outcome for one sprite, as --json prints it.
type labelResult struct {
	Sprite string   `json:"sprite"`
	OK     bool     `json:"ok"`
	Labels []string `json:"labels,omitempty"`
	Error  string   `json:"error,omitempty"`
}

func runLabels(ctx context.Context, s *session, action string) error {
	ios := iostreams.FromContext(ctx)
	colorize := ios.ColorScheme()

	args := flag.Args(ctx)
	label := args[0]

	if strings.TrimSpace(label) == "" {
		return errors.New("the label must not be empty")
	}

	var names []string
	for _, name := range args[1:] {
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}

	jsonOut := jsonOutput(ctx)
	results := make([]labelResult, 0, len(names))
	failed := 0

	for _, name := range names {
		labels, err := changeLabel(ctx, s, name, action, label)
		if ctx.Err() != nil {
			return ctx.Err()
		}

		result := labelResult{Sprite: name, OK: err == nil, Labels: labels}
		if err != nil {
			result.Error = err.Error()
			failed++
		}

		results = append(results, result)

		if jsonOut {
			continue
		}

		if err != nil {
			fmt.Fprintf(ios.Out, "%s %s: %v\n", colorize.FailureIcon(), name, err)

			continue
		}

		current := "(none)"
		if len(labels) > 0 {
			current = strings.Join(labels, ", ")
		}

		fmt.Fprintf(ios.Out, "%s %s: labels %s\n", colorize.SuccessIcon(), name, current)
	}

	if jsonOut {
		if err := writeJSON(ios.Out, results); err != nil {
			return err
		}
	}

	if failed > 0 {
		verb := "add"
		if action == "remove" {
			verb = "remove"
		}

		return fmt.Errorf("failed to %s label %s on %d of %d sprites", verb, label, failed, len(names))
	}

	return nil
}

// changeLabel adds or removes label on one sprite and returns its labels
// after. A sprite in a cluster changes on the cluster's API, which applies
// the change to the labels the sprite has then; anything else, such as a
// Sprites 1 sprite, takes its whole new list of labels.
func changeLabel(ctx context.Context, s *session, name, action, label string) ([]string, error) {
	var info struct {
		Backend   string   `json:"backend"`
		ClusterID string   `json:"cluster_id"`
		Labels    []string `json:"labels"`
	}
	if err := s.getJSON(ctx, spritePath(name, ""), &info); err != nil {
		return nil, err
	}

	if info.ClusterID == "" || info.Backend == "sprites_1" {
		return replaceLabels(ctx, s, name, action, label, info.Labels)
	}

	key := "add_labels"
	if action == "remove" {
		key = "remove_labels"
	}

	path := "/v1/clusters/" + url.PathEscape(info.ClusterID) + "/sprites/" + url.PathEscape(name)

	resp, err := s.apiStream(ctx, http.MethodPut, path, map[string]any{key: []string{label}})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	var (
		labels []string
		done   bool
	)

	err = readEvents(resp.Body, func(ev *apiEvent) error {
		switch ev.Type {
		case "error":
			return streamError(ev)
		case "sprite":
			var sprite struct {
				Labels []string `json:"labels"`
			}
			if err := ev.decode(&sprite); err != nil {
				return err
			}

			labels, done = sprite.Labels, true
		}

		return nil
	})

	switch {
	case err != nil:
		return nil, err
	case !done:
		return nil, errors.New("the Sprites API ended the update without a result")
	}

	return labels, nil
}

// replaceLabels changes a sprite's labels by sending the whole list.
func replaceLabels(ctx context.Context, s *session, name, action, label string, current []string) ([]string, error) {
	labels := slices.DeleteFunc(slices.Clone(current), func(l string) bool { return l == label })
	if action == "add" {
		labels = append(labels, label)
	}

	if labels == nil {
		labels = []string{}
	}

	resp, err := s.apiCall(ctx, http.MethodPut, spritePath(name, ""), map[string]any{"labels": labels})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	var sprite struct {
		Labels []string `json:"labels"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&sprite); err != nil || sprite.Labels == nil {
		return labels, nil //nolint:nilerr // the update succeeded; the reply just doesn't say the labels
	}

	return sprite.Labels, nil
}

// streamError describes an "error" event, which some endpoints send as a
// "reason" rather than under "error".
func streamError(ev *apiEvent) error {
	var fields struct {
		Reason json.RawMessage `json:"reason"`
	}

	if len(ev.Error) == 0 && ev.decode(&fields) == nil && len(fields.Reason) > 0 {
		var text string
		if json.Unmarshal(fields.Reason, &text) == nil {
			return errors.New(strings.ReplaceAll(text, "_", " "))
		}

		return fmt.Errorf("%s", fields.Reason)
	}

	return ev.err()
}
