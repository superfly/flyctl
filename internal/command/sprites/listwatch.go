package sprites

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	sprites "github.com/superfly/sprites-go"

	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/iostreams"
)

// watchInterval is how often `list --watch` lists the sprites again where
// the change feed is not available. It is a variable so tests need not wait.
var watchInterval = 2 * time.Second

const (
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
// change feed that ended or failed soon after it was following. feedGiveUp is
// how long the feed may keep failing to follow before watch polls instead,
// and feedFirstGiveUp the same before it has ever followed, when there is no
// list on screen yet. They are variables so tests need not wait for them.
var (
	feedRetryInitial = time.Second
	feedRetryMax     = 30 * time.Second
	feedGiveUp       = 5 * time.Minute
	feedFirstGiveUp  = 10 * time.Second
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

// isRetryable reports whether err, from opening or reading the change feed
// or listing the sprites, may pass: the connection was refused, reset, cut
// off or timed out, the name lookup failed for the moment, or the API
// answered 429, 502, 503 or 504. Anything else, such as a certificate error,
// a host that doesn't exist or another status, will not change on a retry.
// Callers check their own context first: its end is not retried.
func isRetryable(err error) bool {
	if err == nil {
		return false
	}

	if errors.Is(err, context.Canceled) {
		return false
	}

	// A context's own deadline is not retried, bare or as a request's
	// error. A dial or header timeout also matches context.DeadlineExceeded,
	// but wraps it, so it is told apart by being the error itself.
	inner := err
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		inner = urlErr.Err
	}

	if inner == context.DeadlineExceeded { //nolint:errorlint // only the bare value, not a timeout that matches it
		return false
	}

	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}

	gateway := func(status int) bool {
		return status == http.StatusTooManyRequests || status == http.StatusBadGateway ||
			status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
	}

	var apiErr *sprites.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode != 0 {
		return gateway(apiErr.StatusCode)
	}

	if m := httpStatusRegex.FindStringSubmatch(err.Error()); m != nil {
		status, _ := strconv.Atoi(m[1])
		return gateway(status)
	}

	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETDOWN) || errors.Is(err, syscall.ETIMEDOUT) ||
		isWinsockRetryable(err) {
		return true
	}

	// A lookup can fail while the network is down; only a host that doesn't
	// exist won't pass.
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return !dnsErr.IsNotFound
	}

	return false
}

// retryWait is how long to wait before retrying after err: wait, or longer
// when the API said to wait longer, as for a 429.
func retryWait(err error, wait time.Duration) time.Duration {
	var apiErr *sprites.APIError
	if errors.As(err, &apiErr) {
		if after := time.Duration(apiErr.GetRetryAfterSeconds()) * time.Second; after > wait {
			return after
		}
	}

	return wait
}

// watchList keeps the list on screen up to date until the context is
// cancelled: from the organization's change feed, or by listing again every
// watchInterval where the feed is not available.
func watchList(ctx context.Context, s *session, prefix string) error {
	ios := iostreams.FromContext(ctx)

	// --watch runs until Ctrl-C, so a coding agent would wait until its tool
	// timed out. A script or a pipe, such as | tee, gets each listing after
	// the last.
	if marker := ios.AgentRun(); marker != "" {
		suggestion := "Run fly sprites list without --watch to list the sprites once."
		if ios.IsStdinTTY() && ios.IsStdoutTTY() {
			suggestion = marker + " is set, so flyctl assumes a coding agent ran it, and --watch runs until Ctrl-C. " +
				suggestion + " If a person is at this terminal, set FLY_NO_PROMPT=0."
		}

		return flyerr.WithSuggestion(errors.New("--watch is not supported for non-interactive sessions"), suggestion)
	}

	var (
		delay = feedRetryInitial
		// failingSince is when the feed last stopped following, if it has
		// failed to follow since.
		failingSince time.Time
		// everFollowed is set once the feed has followed and drawn a list.
		everFollowed bool
	)

	for {
		var following time.Time
		err := followList(ctx, s, prefix, &following)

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

		giveUp := feedGiveUp
		if !everFollowed {
			giveUp = feedFirstGiveUp
		}

		switch {
		case !following.IsZero():
			failingSince, everFollowed = time.Time{}, true
		case failingSince.IsZero():
			failingSince = time.Now()
		case time.Since(failingSince) >= giveUp:
			// Failing for this long is not a blip.
			return pollList(ctx, s, prefix, err)
		}

		// The feed ended, as it does after an hour, or broke: open it again
		// and list again, so no change falls between the two. A feed that
		// followed for a while is reopened at once; otherwise each reopen
		// waits longer than the last.
		healthy := !following.IsZero() && time.Since(following) >= feedHealthy
		if healthy {
			delay = feedRetryInitial
		}

		if err != nil {
			wait := delay
			if healthy {
				wait = 0
			}

			if after := retryWait(err, wait); after > wait {
				wait, delay = after, after
			}

			fmt.Fprintf(ios.ErrOut, "The change feed was lost (%v); reconnecting in %s...\n", err, wait)
		}

		if healthy {
			continue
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
// normally and a *feedBroken when it breaks, to be opened again. following is
// set to when the feed started following and the list was drawn, if it was.
func followList(ctx context.Context, s *session, prefix string, following *time.Time) error {
	ios := iostreams.FromContext(ctx)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	path := "/v1/changefeed?timeout_ms=" + strconv.FormatInt(changefeedTimeout.Milliseconds(), 10)

	resp, err := s.apiStream(ctx, http.MethodGet, path, nil)
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return nil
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
		if ctx.Err() != nil {
			return nil
		}

		if isRetryable(err) {
			return &feedBroken{err}
		}

		return listError(err)
	}

	view := newListView(s, result, prefix)
	if err := view.draw(ios); err != nil {
		return err
	}

	*following = time.Now()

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
			if err != nil {
				// An error event or an unreadable line: open the feed again.
				return &feedBroken{err}
			}

			if done {
				return nil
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
				// Cut off before it started, mid-line or not. Only the API
				// saying so makes the feed unavailable; a feed that keeps
				// failing like this is given up on after feedGiveUp.
				err := <-readErr
				if err == nil {
					err = errors.New("the change feed ended before it started")
				}

				return &feedBroken{err}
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
	clearScreen(ios)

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

		switch {
		case err == nil:
		case ctx.Err() != nil:
			return nil
		case isRetryable(err):
			// Keep the last list on screen and try again, at the next tick
			// or when the API said to.
			wait := retryWait(err, watchInterval)
			fmt.Fprintf(ios.ErrOut, "Listing the sprites failed (%v); trying again in %s...\n", err, wait)

			select {
			case <-ctx.Done():
				return nil
			case <-time.After(wait):
			}

			continue
		default:
			return listError(err)
		}

		clearScreen(ios)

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

// clearScreen clears a terminal before a redraw. Anywhere else, such as a pipe
// to tee, each listing follows the last.
func clearScreen(ios *iostreams.IOStreams) {
	if ios.IsStdoutTTY() {
		fmt.Fprint(ios.Out, "\033[H\033[2J")
	}
}
