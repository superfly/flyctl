package sprites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	sprites "github.com/superfly/sprites-go"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyerr"
)

// resourceFlags are the flags that set a sprite's resources and idle policy.
// create adds the settings fixed at creation; update adds --auto-idle, which
// only matters when an earlier --no-auto-idle needs undoing.
func resourceFlags(create bool) []flag.Flag {
	flags := []flag.Flag{
		flag.Int{
			Name:        "max-cpus",
			Description: "Number of vCPUs the sprite can use",
		},
		flag.Float64{
			Name:        "max-ram-gb",
			Description: "Memory the sprite can use, in GiB",
		},
		flag.Float64{
			Name:        "max-disk-gb",
			Description: "Size of the sprite's root filesystem, in GiB. It can grow but not shrink",
		},
		flag.Duration{
			Name:        "idle-timeout",
			Description: "How long the sprite stays running once idle, from 10s to 24h",
		},
		flag.Bool{
			Name:        "no-auto-idle",
			Description: "Keep the sprite running when idle, until it is stopped",
		},
	}

	if create {
		return append(flags,
			flag.Bool{
				Name:        "ephemeral-disk",
				Description: "Rebuild the sprite's disk from its image at every cold start. A sprite with one has no checkpoints",
			},
			// Hidden until Sprite secrets have had a security audit; it still
			// works for anyone already using it.
			flag.StringArray{
				Name:        "secret",
				Description: "Secret environment variable for every process in the sprite, as NAME=VALUE (can be repeated)",
				Hidden:      true,
			},
		)
	}

	return append(flags, flag.Bool{
		Name:        "auto-idle",
		Description: "Stop the sprite when it has been idle for --idle-timeout (the default)",
	})
}

// resourceConfig returns the sprite config the resource and idle flags set,
// or nil when none is set. A flag the command doesn't have reads as unset.
func resourceConfig(ctx context.Context) (map[string]any, error) {
	config := map[string]any{}

	if flag.IsSpecified(ctx, "max-cpus") {
		n := flag.GetInt(ctx, "max-cpus")
		if n < 1 {
			return nil, fmt.Errorf("invalid --max-cpus %d: must be at least 1", n)
		}

		config["max_cpus"] = n
	}

	for _, name := range []string{"max-ram-gb", "max-disk-gb"} {
		if !flag.IsSpecified(ctx, name) {
			continue
		}

		gb := flag.GetFloat64(ctx, name)
		if gb <= 0 || math.IsNaN(gb) || math.IsInf(gb, 0) {
			return nil, fmt.Errorf("invalid --%s %g: must be positive", name, gb)
		}

		config[strings.ReplaceAll(name, "-", "_")] = gb
	}

	if flag.IsSpecified(ctx, "idle-timeout") {
		d := flag.GetDuration(ctx, "idle-timeout")
		if d.Milliseconds() < 1 {
			return nil, fmt.Errorf("invalid --idle-timeout %s: must be positive", d)
		}

		config["idle_timeout_ms"] = d.Milliseconds()
	}

	autoIdle, noAutoIdle := flag.GetBool(ctx, "auto-idle"), flag.GetBool(ctx, "no-auto-idle")

	switch {
	case autoIdle && noAutoIdle:
		return nil, errors.New("--auto-idle and --no-auto-idle cannot be combined")
	case autoIdle:
		config["auto_idle"] = true
	case noAutoIdle:
		config["auto_idle"] = false
	}

	if flag.GetBool(ctx, "ephemeral-disk") {
		config["ephemeral_disk"] = true
	}

	if len(config) == 0 {
		return nil, nil
	}

	return config, nil
}

// parseSecrets reads --secret NAME=VALUE pairs. It returns nil when there
// are none.
func parseSecrets(values []string) (map[string]string, error) {
	if len(values) == 0 {
		return nil, nil
	}

	secrets := make(map[string]string, len(values))

	for _, v := range values {
		name, value, ok := strings.Cut(v, "=")
		if !ok || name == "" {
			return nil, errors.New("invalid --secret: must be NAME=VALUE")
		}

		secrets[name] = value
	}

	return secrets, nil
}

// createRequest is the body of a create request that sets resources,
// secrets or the other fields in extra (see createOptions), which the SDK's
// create request predates. It returns nil when none is set, so the SDK's
// request will do.
func createRequest(name string, labels []string, config map[string]any, secrets map[string]string, extra map[string]any) map[string]any {
	if config == nil && secrets == nil && extra == nil {
		return nil
	}

	body := map[string]any{"name": name}
	for k, v := range extra {
		body[k] = v
	}
	if len(labels) > 0 {
		body["labels"] = labels
	}
	if config != nil {
		body["config"] = config
	}
	if secrets != nil {
		body["secrets"] = secrets
	}

	return body
}

// Only the extended create request needs Sprites 2. An organization can
// keep macaroon tokens after switching new sprites back to Sprites 1.
func (s *session) checkCreateBackend(ctx context.Context) error {
	return s.createBackend(ctx, false)
}

func (s *session) requireCreateBackend(ctx context.Context) error {
	return s.createBackend(ctx, true)
}

func (s *session) createBackend(ctx context.Context, required bool) error {
	var reply struct {
		Settings struct {
			NewSpriteBackend string `json:"new_sprite_backend"`
		} `json:"settings"`
	}

	// A token may allow creation but not reading settings. Bound the
	// optional lookup and still check the actual backend after creation.
	lookup, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := s.getJSON(lookup, "/v1/organization/settings", &reply); err != nil {
		if required && ctx.Err() == nil {
			next := "Try again."
			var apiErr *sprites.APIError
			if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden) {
				next = "This token can't read the organization's settings. Use a token that can, such as your own login."
			}

			return flyerr.WithSuggestion(
				fmt.Errorf("--require-sprites-2: couldn't read the Sprites settings of organization %s, so nothing was created: %w", s.orgDisplay(), err),
				next,
			)
		}

		return ctx.Err()
	}

	if reply.Settings.NewSpriteBackend == "fly_machine" {
		err := fmt.Errorf("creating a sprite with these settings requires Sprites 2, but organization %s creates Sprites 1 sprites", s.orgDisplay())
		if required && s.Org != "" {
			return flyerr.WithSuggestion(err, fmt.Sprintf("An admin can turn on Sprites 2 at https://fly.io/dashboard/%s/settings.", s.Org))
		}

		return err
	}

	if required && reply.Settings.NewSpriteBackend != "compute_provider" {
		return flyerr.WithSuggestion(
			fmt.Errorf("--require-sprites-2: the Sprites settings of organization %s don't say it creates Sprites 2 sprites, so nothing was created", s.orgDisplay()),
			"Try again.",
		)
	}

	return nil
}

// createTimeout bounds how long a create waits for the API to reply. It is
// a variable so tests need not wait for it.
var createTimeout = 10 * time.Minute

// createSprite sends a create request built by createRequest. A Sprites 1
// sprite is created without the settings and secrets, so that fails, naming
// the sprite that now exists.
func createSprite(ctx context.Context, s *session, body map[string]any) (*sprites.Sprite, error) {
	name, _ := body["name"].(string)

	// The API may pull an image or start the sprite before it replies, which
	// can outlast apiCall's header timeout, so allow it far longer. Still
	// bound it, so a request the API never answers doesn't hang the command.
	createCtx, cancel := context.WithTimeout(ctx, createTimeout)
	defer cancel()

	resp, err := s.apiStream(createCtx, http.MethodPost, "/v1/sprites", body)
	if err != nil {
		// Only the bound running out, not a dial timeout, means the request
		// may have been acted on without a reply.
		if errors.Is(createCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			check := "fly sprites list --prefix " + name
			if s.Org != "" {
				check += " --org " + s.Org
			}

			return nil, flyerr.WithSuggestion(
				fmt.Errorf("failed to create sprite: the Sprites API did not reply within %s", createTimeout),
				fmt.Sprintf("The sprite may have been created anyway. Check with '%s' before trying again.", check),
			)
		}

		return nil, fmt.Errorf("failed to create sprite: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	var created struct {
		Name    string `json:"name"`
		Backend string `json:"backend"`
		// The names of the secrets the sprite has, nil when the reply
		// leaves them out.
		SecretEnvNames *[]string `json:"secret_env_names"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		return nil, fmt.Errorf("created sprite %s, but failed to read the reply: %w", name, err)
	}

	if created.Name != "" {
		name = created.Name
	}

	if created.Backend == "sprites_1" {
		// Name the organization, so the command can't reach a same-named
		// sprite elsewhere, and leave destroy's confirmation in place.
		destroy := "fly sprites destroy " + name
		if s.Org != "" {
			destroy += " --org " + s.Org
		}

		return nil, flyerr.WithSuggestion(
			fmt.Errorf("created sprite %s, but it runs on Sprites 1, which ignores the requested Sprites 2 settings", name),
			fmt.Sprintf("If it needs them, destroy it with '%s'.", destroy),
		)
	}

	secrets, _ := body["secrets"].(map[string]string)
	if missing := missingSecrets(secrets, created.SecretEnvNames); len(missing) > 0 {
		destroy := "fly sprites destroy " + name
		if s.Org != "" {
			destroy += " --org " + s.Org
		}

		return nil, flyerr.WithSuggestion(
			fmt.Errorf("created sprite %s, but the Sprites API did not set its secrets %s", name, strings.Join(missing, ", ")),
			fmt.Sprintf("Sprite secrets are not available to every organization. If the sprite needs them, destroy it with '%s'.", destroy),
		)
	}

	return s.Client.Sprite(name), nil
}

// missingSecrets returns, sorted, the names of the requested secrets that a
// create reply's secret_env_names lacks. The API ignores secrets for an
// organization without them, so the create succeeds regardless. A reply
// without the field (got is nil) can't say, so nothing is missing.
func missingSecrets(requested map[string]string, got *[]string) []string {
	if got == nil {
		return nil
	}

	var missing []string

	for name := range requested {
		if !slices.Contains(*got, name) {
			missing = append(missing, name)
		}
	}

	slices.Sort(missing)

	return missing
}

// updateResources sends a sprite update with fields only Sprites 2 takes,
// such as "config" and "access_policy", and returns the sprite's resource
// and idle settings afterwards. The API answers such an update with a stream
// that ends in the updated sprite or an error.
func updateResources(ctx context.Context, s *session, name string, body map[string]any) (json.RawMessage, error) {
	resp, err := s.apiStream(ctx, http.MethodPut, spritePath(name, ""), body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	var updated json.RawMessage

	err = readEvents(resp.Body, func(ev *apiEvent) error {
		switch ev.Type {
		case "error":
			return ev.err()
		case "sprite":
			var fields struct {
				Config json.RawMessage `json:"config"`
			}
			if err := ev.decode(&fields); err != nil {
				return err
			}

			updated = fields.Config
			if updated == nil {
				updated = json.RawMessage("{}")
			}
		}

		return nil
	})

	switch {
	case err != nil:
		return nil, err
	case updated == nil:
		return nil, errors.New("the Sprites API ended the stream without the updated sprite")
	}

	return updated, nil
}
