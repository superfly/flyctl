package apptemplate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/graphql"
)

type appIdentity struct {
	ID  int32
	Org string
}

var lookupApp = func(ctx context.Context, name string) (*appIdentity, error) {
	app, err := flyutil.ClientFromContext(ctx).GetAppCompact(ctx, name)
	var gqlErr *graphql.GraphQLError
	switch {
	case err == nil:
		id := &appIdentity{ID: app.InternalNumericID}
		if app.Organization != nil {
			id.Org = app.Organization.Slug
		}

		return id, nil
	case errors.As(err, &gqlErr) && gqlErr.Extensions.Code == "NOT_FOUND":
		return nil, nil
	default:
		return nil, err
	}
}

// Record is what a template launch made, kept on this computer so that
// destroy removes all of it.
type Record struct {
	App      string    `json:"app"`
	AppID    int32     `json:"app_id,omitempty"`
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

func saveRecord(path string, rec *Record) error {
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

	return os.WriteFile(path, data, 0o600)
}

// ErrDeclined is what Destroy returns when the user says no.
var ErrDeclined = errors.New("nothing was destroyed")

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
	if rec.App != app {
		return fmt.Errorf("%s is a record of %q, not %q. Destroy it by hand", path, rec.App, app)
	}

	type step struct {
		what  string
		args  []string
		clear func()
	}
	var steps []step
	if rec.Sprite != "" {
		steps = append(steps, step{"the Sprite " + rec.Sprite, []string{"sprites", "destroy", rec.Sprite, "-o", rec.Org, "--yes"}, func() { rec.Sprite = "" }})
	}
	if rec.Storage != "" {
		steps = append(steps, step{"the bucket " + rec.Storage, []string{"storage", "destroy", rec.Storage, "--yes"}, func() { rec.Storage = "" }})
	}
	if rec.Redis != "" {
		steps = append(steps, step{"the Redis database " + rec.Redis, []string{"redis", "destroy", rec.Redis, "--yes"}, func() { rec.Redis = "" }})
	}
	if rec.Postgres != "" {
		steps = append(steps, step{"the Postgres cluster " + rec.Postgres, []string{"mpg", "destroy", rec.Postgres, "--yes"}, func() { rec.Postgres = "" }})
	}
	appGone := false
	if rec.Target != "sprite" {
		found, err := lookupApp(ctx, rec.App)
		if err != nil {
			return err
		}
		switch {
		case found == nil:
			appGone = true
		case found.Org != rec.Org || (rec.AppID != 0 && found.ID != rec.AppID):
			return fmt.Errorf("the app %s in %s isn't the one the launch made, which was in %s. Destroy it by hand, and remove %s", rec.App, found.Org, rec.Org, path)
		default:
			steps = append(steps, step{"the app " + rec.App, []string{"apps", "destroy", rec.App, "--yes"}, func() {}})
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
				return ErrDeclined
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
			continue
		}
		s.clear()
		if err := saveRecord(path, &rec); err != nil {
			return err
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("couldn't destroy %v; the record stays in %s", failed, path)
	}

	if dir := filepath.Clean(rec.Dir); rec.Dir != "" && filepath.Dir(dir) == filepath.Clean(os.TempDir()) {
		_ = os.RemoveAll(dir)
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	fmt.Fprintf(out, "\nDestroyed %s and everything its launch made.\n", rec.App)

	return nil
}
