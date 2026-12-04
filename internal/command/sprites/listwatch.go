package sprites

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	sprites "github.com/superfly/sprites-go"

	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/iostreams"
)

const (
	// watchInterval is how often `list --watch` lists the sprites again
	// where the change feed is not available.
	watchInterval = 2 * time.Second

	// changefeedTimeout is the longest the API holds a change feed open.
	changefeedTimeout = time.Hour

	// redrawDelay gathers a burst of changes into one redraw.
	redrawDelay = 200 * time.Millisecond

	// feedHealthy is how long a change feed must have lasted for it to be
	// opened again at once when it ends. One that ends sooner is reopened
	// after a delay that doubles each time, so a feed that keeps breaking
	// doesn't have the list reloaded as fast as the API answers.
	feedHealthy = 30 * time.Second
)

// feedRetryInitial and feedRetryMax bound the delay before reopening a
// change feed that ended or failed to open soon after the last one opened.
// They are variables so tests need not wait for them.
var (
	feedRetryInitial = time.Second
	feedRetryMax     = 30 * time.Second
)

// feedUnavailable is why the change feed could not be opened, such as a
// token without full access or an API without the feed.
type feedUnavailable struct{ err error }

func (e *feedUnavailable) Error() string { return e.err.Error() }

// feedBroken is a change feed that stopped without ending, or a listing or
// reopening that failed in a way that may pass. The feed is opened again.
type feedBroken struct{ err error }

func (e *feedBroken) Error() string { return e.err.Error() }

func (e *feedBroken) Unwrap() error { return e.err }

// isRetryable reports whether err, from opening the change feed or listing
// the sprites, may pass: the connection failed, or the API was unavailable.
// Anything else, such as a 4xx, will not change on a retry.
func isRetryable(err error) bool {
	return isConnectionDrop(err) || isTransient(err)
}

// watchList keeps the list on screen up to date until the context is
// cancelled: from the organization's change feed, or by listing again every
// watchInterval where the feed is not available.
func watchList(ctx context.Context, s *session, prefix string) error {
	ios := iostreams.FromContext(ctx)

	// --watch runs until Ctrl-C, so it needs a person at a terminal: not a
	// script or a coding agent, which would wait until its tool timed out.
	terminal := ios.IsStdinTTY() && ios.IsStdoutTTY()
	if marker := ios.AgentRun(); !terminal || marker != "" {
		suggestion := "Run fly sprites list without --watch to list the sprites once."
		if terminal {
			suggestion = marker + " is set, so flyctl assumes a coding agent ran it, and --watch runs until Ctrl-C. " +
				suggestion + " If a person is at this terminal, set FLY_NO_PROMPT=0."
		}

		return flyerr.WithSuggestion(errors.New("--watch is not supported for non-interactive sessions"), suggestion)
	}

	delay := feedRetryInitial

	for {
		opened := time.Now()
		err := followList(ctx, s, prefix)

		var (
			unavailable *feedUnavailable
			broken      *feedBroken
		)

		switch {
		case ctx.Err() != nil:
			return nil
		case errors.As(err, &unavailable):
			return pollList(ctx, s, prefix, unavailable.err)
		case err != nil && !errors.As(err, &broken):
			return err
		}

		// The feed ended, as it does after an hour, or broke: open it again
		// and list again, so no change falls between the two. A feed that
		// lasted is reopened at once; one that didn't waits, longer each time.
		if time.Since(opened) >= feedHealthy {
			delay = feedRetryInitial
			continue
		}

		if err != nil {
			fmt.Fprintf(ios.ErrOut, "The change feed was lost (%v); reconnecting in %s...\n", err, delay)
		}

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}

		delay = min(delay*2, feedRetryMax)
	}
}

// forwardEvents reads the change feed from body into events until it ends or
// ctx is done, then sends why it stopped to readErr and closes events.
func forwardEvents(ctx context.Context, body io.Reader, events chan<- *apiEvent, readErr chan<- error) {
	readErr <- readEvents(body, func(ev *apiEvent) error {
		select {
		case events <- ev:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	close(events)
}

// followList opens the change feed, lists the sprites, and redraws the list
// as changes arrive, until the feed ends. It returns nil when the feed ends
// normally or breaks, to be opened again.
func followList(ctx context.Context, s *session, prefix string) error {
	ios := iostreams.FromContext(ctx)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	path := "/v1/changefeed?timeout_ms=" + strconv.FormatInt(changefeedTimeout.Milliseconds(), 10)

	resp, err := s.apiStream(ctx, http.MethodGet, path, nil)
	switch {
	case err == nil:
	case isRetryable(err):
		// A network failure says nothing about whether the feed is
		// available; only a refusal does.
		return &feedBroken{err}
	default:
		return &feedUnavailable{err}
	}
	defer resp.Body.Close() //nolint:errcheck

	events := make(chan *apiEvent, 64)
	readErr := make(chan error, 1)

	go forwardEvents(ctx, resp.Body, events, readErr)

	// List only once the feed is following, so no change falls between the
	// listing and the feed. Changes that arrive meanwhile wait in events.
	if err := awaitFollowing(ctx, events, readErr); err != nil {
		return err
	}

	result, err := s.Client.ListAllSpritesResult(ctx, prefix, nil)
	if err != nil {
		if isRetryable(err) {
			return &feedBroken{err}
		}

		return listError(err)
	}

	view := newListView(s, result, prefix)
	if err := view.draw(ios); err != nil {
		return err
	}

	redraw := time.NewTimer(redrawDelay)
	redraw.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-redraw.C:
			if err := view.draw(ios); err != nil {
				return err
			}
		case ev, ok := <-events:
			if !ok {
				// The feed broke; open it again.
				err := <-readErr
				if err == nil {
					err = errors.New("the change feed closed")
				}

				return &feedBroken{err}
			}

			done, err := view.apply(ev)
			if err != nil || done {
				return err
			}

			redraw.Reset(redrawDelay)
		}
	}
}

// awaitFollowing waits for the change feed to say it is following.
func awaitFollowing(ctx context.Context, events <-chan *apiEvent, readErr <-chan error) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-events:
			if !ok {
				err := <-readErr
				if err == nil {
					err = errors.New("the change feed ended before it started")
				}

				return &feedUnavailable{err}
			}

			switch ev.Type {
			case "error":
				return &feedUnavailable{ev.err()}
			case "changefeed_status":
				return nil
			}
		}
	}
}

// listView is the list --watch shows, kept up to date from the change feed.
type listView struct {
	s       *session
	prefix  string
	org     *sprites.OrgInfo
	sprites map[string]*sprites.Sprite
	updated time.Time
}

func newListView(s *session, result *sprites.ListResult, prefix string) *listView {
	v := &listView{s: s, prefix: prefix, org: result.Org, sprites: map[string]*sprites.Sprite{}, updated: time.Now()}
	for _, sp := range result.Sprites {
		v.sprites[sp.Name()] = sp
	}

	return v
}

// feedSprite is a sprite as the change feed sends it.
type feedSprite struct {
	Name          string               `json:"name"`
	ClusterID     string               `json:"cluster_id"`
	ID            string               `json:"id"`
	Organization  string               `json:"organization"`
	Status        string               `json:"status"`
	URL           string               `json:"url"`
	URLSettings   *sprites.URLSettings `json:"url_settings"`
	Labels        []string             `json:"labels"`
	CreatedAt     time.Time            `json:"created_at"`
	UpdatedAt     time.Time            `json:"updated_at"`
	UpdatedAtMS   int64                `json:"updated_at_ms"`
	LastRunningAt *time.Time           `json:"last_running_at"`
	LastWarmingAt *time.Time           `json:"last_warming_at"`
}

// apply updates the view with one event. It reports done when the feed has
// ended.
func (v *listView) apply(ev *apiEvent) (done bool, err error) {
	switch ev.Type {
	case "error":
		return true, ev.err()
	case "changefeed_status":
		var fields struct {
			Status string `json:"status"`
		}
		if err := ev.decode(&fields); err != nil {
			return true, err
		}

		return fields.Status != "following", nil
	case "sprite":
		var change struct {
			Sprite feedSprite `json:"sprite"`
		}
		if err := ev.decode(&change); err != nil {
			return true, fmt.Errorf("the change feed sent an unreadable sprite: %w", err)
		}

		v.update(&change.Sprite)
	case "sprite_deleted":
		var gone struct {
			Name      string `json:"name"`
			ClusterID string `json:"cluster_id"`
		}
		if err := ev.decode(&gone); err != nil {
			return true, err
		}

		if inDefaultCluster(gone.ClusterID) {
			delete(v.sprites, gone.Name)
		}
	}

	// Heartbeats only redraw, so ages stay current.
	v.updated = time.Now()

	return false, nil
}

func inDefaultCluster(id string) bool {
	return id == "" || id == "default"
}

// update records a sprite the feed sent, unless what the view has is newer.
func (v *listView) update(rec *feedSprite) {
	// The list covers the default cluster's sprites, by name.
	if rec.Name == "" || !inDefaultCluster(rec.ClusterID) || !strings.HasPrefix(rec.Name, v.prefix) {
		return
	}

	updatedAt := rec.UpdatedAt
	if rec.UpdatedAtMS > 0 {
		updatedAt = time.UnixMilli(rec.UpdatedAtMS)
	}

	old := v.sprites[rec.Name]
	if old != nil && !updatedAt.IsZero() && updatedAt.Before(old.UpdatedAt) {
		return
	}

	sp := v.s.Client.Sprite(rec.Name)
	sp.ID = rec.ID
	sp.OrganizationName = rec.Organization
	sp.Status = listStatus(rec.Status)
	sp.URL = rec.URL
	sp.URLSettings = rec.URLSettings
	sp.Labels = rec.Labels
	sp.CreatedAt = rec.CreatedAt
	sp.UpdatedAt = updatedAt
	sp.LastRunningAt = rec.LastRunningAt
	sp.LastWarmingAt = rec.LastWarmingAt

	// The feed's record leaves out some of what the list has.
	if old != nil {
		if sp.ID == "" {
			sp.ID = old.ID
		}

		if sp.OrganizationName == "" {
			sp.OrganizationName = old.OrganizationName
		}

		if sp.URL == "" {
			sp.URL = old.URL
		}

		if sp.URLSettings == nil {
			sp.URLSettings = old.URLSettings
		}

		if sp.CreatedAt.IsZero() {
			sp.CreatedAt = old.CreatedAt
		}

		if sp.LastRunningAt == nil {
			sp.LastRunningAt = old.LastRunningAt
		}

		if sp.LastWarmingAt == nil {
			sp.LastWarmingAt = old.LastWarmingAt
		}
	}

	v.sprites[rec.Name] = sp
}

// listStatus is the status the list shows for one the change feed sends,
// which names the runtime's state, such as warm_stopped for warm.
func listStatus(status string) string {
	switch status {
	case "running", "warm", "cold", "error":
		return status
	case "booting", "waiting_for_image", "resuming":
		return "running"
	case "suspended", "warm_stopped", "suspending":
		return "warm"
	case "failed":
		return "error"
	default:
		return "cold"
	}
}

func (v *listView) result() *sprites.ListResult {
	result := &sprites.ListResult{Sprites: make([]*sprites.Sprite, 0, len(v.sprites))}
	for _, sp := range v.sprites {
		result.Sprites = append(result.Sprites, sp)
	}

	slices.SortFunc(result.Sprites, func(a, b *sprites.Sprite) int { return strings.Compare(a.Name(), b.Name()) })

	if v.org != nil {
		org := *v.org
		org.Running, org.Warm, org.Cold = 0, 0, 0

		for _, sp := range result.Sprites {
			switch strings.ToLower(sp.Status) {
			case "running":
				org.Running++
			case "warm":
				org.Warm++
			default:
				org.Cold++
			}
		}

		result.Org = &org
	}

	return result
}

func (v *listView) draw(ios *iostreams.IOStreams) error {
	fmt.Fprint(ios.Out, "\033[H\033[2J")

	if err := renderList(ios, v.s, v.result(), v.prefix); err != nil {
		return err
	}

	fmt.Fprintf(ios.Out, "\nFollowing changes; updated %s. Press Ctrl+C to stop.\n", v.updated.Format("15:04:05"))

	return nil
}

// pollList lists the sprites again every watchInterval until the context is
// cancelled. why is why the change feed could not be used.
func pollList(ctx context.Context, s *session, prefix string, why error) error {
	ios := iostreams.FromContext(ctx)

	ticker := time.NewTicker(watchInterval)
	defer ticker.Stop()

	for {
		result, err := s.Client.ListAllSpritesResult(ctx, prefix, nil)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}

			return listError(err)
		}

		fmt.Fprint(ios.Out, "\033[H\033[2J")

		if err := renderList(ios, s, result, prefix); err != nil {
			return err
		}

		fmt.Fprintf(ios.Out, "\nUpdated %s, every %s (the change feed is not available: %v). Press Ctrl+C to stop.\n",
			time.Now().Format("15:04:05"), watchInterval, why)

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
