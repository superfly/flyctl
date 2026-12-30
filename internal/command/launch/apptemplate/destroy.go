package apptemplate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/graphql"
)

var appExists = func(ctx context.Context, name string) (bool, error) {
	_, err := flyutil.ClientFromContext(ctx).GetAppCompact(ctx, name)
	var gqlErr *graphql.GraphQLError
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &gqlErr) && gqlErr.Extensions.Code == "NOT_FOUND":
		return false, nil
	default:
		return false, err
	}
}

// Record is what a template launch made, kept on this computer so that
// destroy removes all of it.
type Record struct {
	App      string    `json:"app"`
	Org      string    `json:"org"`
	Region   string    `json:"region"`
	Template string    `json:"template"`
	Target   string    `json:"target"`
	Postgres string    `json:"postgres_cluster_id,omitempty"`
	Redis    string    `json:"redis,omitempty"`
	Storage  string    `json:"storage,omitempty"`
	Sprite   string    `json:"sprite,omitempty"`
	Dir      string    `json:"dir"`
	Created  time.Time `json:"created"`
}

func recordPath(ctx context.Context, app string) (string, error) {
	if !idPattern.MatchString(app) {
		return "", fmt.Errorf("%q isn't an app name", app)
	}
	return filepath.Join(state.ConfigDirectory(ctx), "template-launches", app+".json"), nil
}

// Destroy destroys an app that a template launch made on this computer, and
// every service the launch made for it.
func Destroy(ctx context.Context, app string) error {
	streams := iostreams.FromContext(ctx)
	out := streams.ErrOut

	path, err := recordPath(ctx, app)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("no template launch of %s on this computer (%s). Destroy it by hand", app, path)
	}
	if err != nil {
		return err
	}
	var rec Record
	if err := json.Unmarshal(data, &rec); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}

	type step struct {
		what string
		args []string
	}
	var steps []step
	if rec.Sprite != "" {
		steps = append(steps, step{"the Sprite " + rec.Sprite, []string{"sprites", "destroy", rec.Sprite, "-o", rec.Org, "--yes"}})
	}
	if rec.Storage != "" {
		steps = append(steps, step{"the bucket " + rec.Storage, []string{"storage", "destroy", rec.Storage, "--yes"}})
	}
	if rec.Redis != "" {
		steps = append(steps, step{"the Redis database " + rec.Redis, []string{"redis", "destroy", rec.Redis, "--yes"}})
	}
	if rec.Postgres != "" {
		steps = append(steps, step{"the Postgres cluster " + rec.Postgres, []string{"mpg", "destroy", rec.Postgres, "--yes"}})
	}
	appGone := false
	if rec.Target != "sprite" {
		exists, err := appExists(ctx, rec.App)
		if err != nil {
			return err
		}
		if exists {
			steps = append(steps, step{"the app " + rec.App, []string{"apps", "destroy", rec.App, "--yes"}})
		} else {
			appGone = true
		}
	}

	fmt.Fprintf(out, "%s was launched from %s on %s, in %s. Destroying:\n", rec.App, rec.Template, rec.Created.Format(time.RFC822), rec.Org)
	for _, s := range steps {
		fmt.Fprintf(out, "  %s\n", s.what)
	}
	if appGone {
		fmt.Fprintf(out, "  the app %s: already gone\n", rec.App)
	}
	if !flag.GetYes(ctx) {
		switch confirmed, err := prompt.Confirm(ctx, "Destroy all of it?"); {
		case err == nil:
			if !confirmed {
				return errors.New("nothing was destroyed")
			}
		case prompt.IsNonInteractive(err):
			return prompt.NonInteractiveError("--yes flag must be specified when not running interactively")
		default:
			return err
		}
	}

	r, err := newRunner(os.TempDir(), out)
	if err != nil {
		return err
	}
	var failed []string
	for _, s := range steps {
		if err := r.run(ctx, s.args...); err != nil {
			failed = append(failed, s.what)
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("couldn't destroy %v; the record stays in %s", failed, path)
	}

	if rec.Dir != "" && strings.HasPrefix(rec.Dir, filepath.Clean(os.TempDir())+string(os.PathSeparator)) {
		_ = os.RemoveAll(rec.Dir)
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	fmt.Fprintf(out, "\nDestroyed %s and everything its launch made.\n", rec.App)

	return nil
}
