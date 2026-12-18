package sprites

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"
	sprites "github.com/superfly/sprites-go"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

func newList() *cobra.Command {
	const (
		short = "List sprites"

		long = `List the sprites in the selected organization.

In a terminal this prints a table. When the output is piped, or with --quiet,
it prints one sprite name per line, for use in scripts. Use --json for full
details.

--watch redraws the table as sprites change, until you interrupt it (Ctrl-C).
It follows the organization's change feed, or lists the sprites again every
2 seconds where the feed is not available. It runs only in a terminal.
`
	)

	cmd := newOrgCommand("list [flags]", short, long, runList)
	cmd.Args = cobra.NoArgs
	cmd.Aliases = []string{"ls"}
	cmd.Example = `  fly sprites list
  fly sprites list -o my-org --prefix dev
  fly sprites list -q
  fly sprites list --json | jq '.sprites[].name'`

	flag.Add(cmd,
		flag.JSONOutput(),
		flag.String{
			Name:        "prefix",
			Description: "Only list sprites whose names start with this prefix",
		},
		flag.Bool{
			Name:        "watch",
			Shorthand:   "w",
			Description: "Keep the list up to date as sprites change, until interrupted. Needs a terminal",
		},
		flag.Bool{
			Name:        "quiet",
			Shorthand:   "q",
			Description: "Only list sprite names, one per line, even in a terminal",
		},
	)

	return cmd
}

// spriteJSON is a sprite as printed by --json. The shape matches the
// standalone sprite CLI's output.
type spriteJSON struct {
	ID            string               `json:"id,omitempty"`
	Name          string               `json:"name"`
	Organization  string               `json:"organization,omitempty"`
	Status        string               `json:"status"`
	URL           string               `json:"url,omitempty"`
	URLSettings   *sprites.URLSettings `json:"url_settings,omitempty"`
	Labels        []string             `json:"labels,omitempty"`
	CreatedAt     *time.Time           `json:"created_at,omitempty"`
	UpdatedAt     *time.Time           `json:"updated_at,omitempty"`
	LastRunningAt *time.Time           `json:"last_running_at,omitempty"`
	LastWarmingAt *time.Time           `json:"last_warming_at,omitempty"`
	BucketName    string               `json:"bucket_name,omitempty"`
	PrimaryRegion string               `json:"primary_region,omitempty"`
	StopReason    *sprites.StopReason  `json:"stop_reason,omitempty"`
}

type listJSON struct {
	Sprites []spriteJSON     `json:"sprites"`
	Org     *sprites.OrgInfo `json:"org"`
}

func spriteToJSON(sprite *sprites.Sprite) spriteJSON {
	nonZero := func(t time.Time) *time.Time {
		if t.IsZero() {
			return nil
		}

		return &t
	}

	return spriteJSON{
		ID:            sprite.ID,
		Name:          sprite.Name(),
		Organization:  sprite.OrganizationName,
		Status:        sprite.Status,
		URL:           sprite.URL,
		URLSettings:   sprite.URLSettings,
		Labels:        sprite.Labels,
		CreatedAt:     nonZero(sprite.CreatedAt),
		UpdatedAt:     nonZero(sprite.UpdatedAt),
		LastRunningAt: sprite.LastRunningAt,
		LastWarmingAt: sprite.LastWarmingAt,
		BucketName:    sprite.BucketName,
		PrimaryRegion: sprite.PrimaryRegion,
		StopReason:    sprite.StopReason,
	}
}

// writeJSON prints a command's --json result the way other fly commands do.
func writeJSON(w io.Writer, v any) error {
	return render.JSON(w, v)
}

func runList(ctx context.Context, s *session) error {
	io := iostreams.FromContext(ctx)

	var (
		prefix  = flag.GetString(ctx, "prefix")
		jsonOut = jsonOutput(ctx)
		watch   = flag.GetBool(ctx, "watch")
		quiet   = flag.GetBool(ctx, "quiet")
	)

	if jsonOut && watch {
		return errors.New("--json cannot be combined with --watch")
	}

	if quiet && watch {
		return errors.New("--quiet cannot be combined with --watch")
	}

	if quiet && jsonOut {
		return errors.New("--quiet cannot be combined with --json")
	}

	if watch {
		return watchList(ctx, s, prefix)
	}

	result, err := listSprites(ctx, s, prefix)
	if err != nil {
		return listError(err)
	}

	switch {
	case jsonOut:
		out := listJSON{Sprites: make([]spriteJSON, len(result.Sprites)), Org: result.Org}
		for i, sprite := range result.Sprites {
			out.Sprites[i] = spriteToJSON(sprite)
		}

		return writeJSON(io.Out, out)
	case quiet || !io.IsStdoutTTY():
		// Piped output is one name per line, so an empty listing writes
		// nothing to stdout. A person piping it into a pager can't tell that
		// from a failure, so say so on their terminal. Not when stderr is
		// redirected too, where a script would read the notice as names.
		if len(result.Sprites) == 0 && io.IsStderrTTY() {
			fmt.Fprintln(io.ErrOut, emptyListMessage(s, prefix))
		}

		for _, sprite := range result.Sprites {
			fmt.Fprintln(io.Out, sprite.Name())
		}

		return nil
	}

	for _, sprite := range result.Sprites {
		sprite.Status = statusText(sprite.Status, sprite.StopReason)
	}

	return renderList(io, s, result, prefix)
}

// listSprites lists the organization's sprites whose names start with prefix,
// following continuation tokens, with the first page's organization totals.
// It stands in for the SDK's ListAllSpritesResult, which drops each sprite's
// labels.
func listSprites(ctx context.Context, s *session, prefix string) (*sprites.ListResult, error) {
	result := &sprites.ListResult{}
	token := ""

	for {
		query := url.Values{"max_results": {"100"}}
		if prefix != "" {
			query.Set("prefix", prefix)
		}
		if token != "" {
			query.Set("continuation_token", token)
		}

		var page sprites.SpriteList
		if err := s.getJSON(ctx, "/v1/sprites?"+query.Encode(), &page); err != nil {
			return nil, err
		}

		if result.Org == nil {
			result.Org = page.Org
		}

		for _, info := range page.Sprites {
			// Only a handle: the session's client has control connections
			// off, so this makes no request.
			sprite := s.Client.Sprite(info.Name)
			sprite.ID = info.ID
			sprite.OrganizationName = info.Organization
			sprite.Status = info.Status
			sprite.Config = info.Config
			sprite.Environment = info.Environment
			sprite.CreatedAt = info.CreatedAt
			sprite.UpdatedAt = info.UpdatedAt
			sprite.BucketName = info.BucketName
			sprite.PrimaryRegion = info.PrimaryRegion
			sprite.URL = info.URL
			sprite.URLSettings = info.URLSettings
			sprite.Labels = info.Labels
			sprite.LastRunningAt = info.LastRunningAt
			sprite.LastWarmingAt = info.LastWarmingAt
			sprite.StopReason = info.StopReason
			result.Sprites = append(result.Sprites, sprite)
		}

		if !page.HasMore || page.NextContinuationToken == "" {
			return result, nil
		}

		token = page.NextContinuationToken
	}
}

func renderList(io *iostreams.IOStreams, s *session, result *sprites.ListResult, prefix string) error {
	if len(result.Sprites) == 0 {
		fmt.Fprintln(io.Out, emptyListMessage(s, prefix))

		return nil
	}

	fmt.Fprintln(io.Out, listSummary(s, result))

	rows := make([][]string, len(result.Sprites))
	for i, sprite := range result.Sprites {
		url := strings.TrimPrefix(strings.TrimPrefix(sprite.URL, "https://"), "http://")
		if url != "" && urlAuth(sprite) == "public" {
			url += " (public)"
		}

		created := ""
		if !sprite.CreatedAt.IsZero() {
			created = formatAge(time.Since(sprite.CreatedAt)) + " ago"
		}

		lastRunning := ""
		if sprite.LastRunningAt != nil && !strings.EqualFold(sprite.Status, "running") {
			lastRunning = formatAge(time.Since(*sprite.LastRunningAt)) + " ago"
		}

		rows[i] = []string{sprite.Name(), sprite.Status, url, created, lastRunning}
	}

	return render.Table(io.Out, "", rows, "Name", "Status", "URL", "Created", "Last Running")
}

// listError adds what failed to an error from listing sprites. The SDK adds
// "failed to list sprites" itself to transport errors, such as a rejected
// token, but returns API errors (any status of 400 or more) bare.
func listError(err error) error {
	if strings.HasPrefix(err.Error(), "failed to list sprites") {
		return err
	}

	return fmt.Errorf("failed to list sprites: %w", err)
}

func emptyListMessage(s *session, prefix string) string {
	if prefix != "" {
		return fmt.Sprintf("No sprites found with prefix '%s' in organization %s", prefix, s.orgDisplay())
	}

	return "No sprites found in organization " + s.orgDisplay()
}

// listSummary reports how many sprites are in each state against the
// organization's limits.
func listSummary(s *session, result *sprites.ListResult) string {
	org := result.Org
	if org == nil {
		org = &sprites.OrgInfo{RunningLimit: len(result.Sprites), WarmLimit: len(result.Sprites)}

		for _, sprite := range result.Sprites {
			switch strings.ToLower(sprite.Status) {
			case "running":
				org.Running++
			case "warm":
				org.Warm++
			case "cold":
				org.Cold++
			}
		}
	}

	name := s.Org
	if name == "" {
		name = org.Name
	}

	return fmt.Sprintf("%s: %d / %d running, %d / %d warm (%d total)",
		name, org.Running, org.RunningLimit, org.Warm, org.WarmLimit, org.Running+org.Warm+org.Cold)
}

// formatAge renders a duration at the precision a list needs.
func formatAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	case d < 48*time.Hour:
		return "1 day"
	default:
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	}
}
