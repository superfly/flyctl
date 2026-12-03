package sprites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/iostreams"
)

func newFork() *cobra.Command {
	const (
		short = "Create a new sprite from a checkpoint of another"

		long = `Create a new sprite with its own copy of a checkpoint's filesystem and
services, and the source sprite's current config, labels, secrets and network
policy.

Without --checkpoint, this command checkpoints the sprite first and forks from
that checkpoint. Without --name, the API names the new sprite
<sprite>-fork-<random>.

With --ephemeral-disk the new sprite rebuilds its disk from the checkpoint at
every cold start. A sprite that itself has an ephemeral disk cannot be forked.
`
	)

	cmd := newCommand("fork [flags] [sprite-name]", short, long, runFork)
	setSpriteArgs(cmd, spriteArgsName)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = `  fly sprites fork my-sprite
  fly sprites fork my-sprite --checkpoint v3 --name my-sprite-test
  fly sprites fork --name scratch --ephemeral-disk --use`

	flag.Add(cmd,
		flag.YesNoop(),
		flag.JSONOutput(),
		flag.String{
			Name:        "checkpoint",
			Description: "Checkpoint to fork from, such as v3. Without it, a new checkpoint is created first",
		},
		flag.String{
			Name:        "name",
			Description: "Name of the new sprite. Default: <sprite>-fork-<random>",
		},
		flag.Bool{
			Name:        "ephemeral-disk",
			Description: "Rebuild the new sprite's disk from the checkpoint at every cold start",
		},
		flag.Bool{
			Name:        "use",
			Description: "Use the new sprite in the current directory, as 'fly sprites use' does",
		},
	)

	return cmd
}

// forkJSON is what fork prints with --json: the source and checkpoint, and
// the new sprite as the API describes it.
type forkJSON struct {
	Source     string          `json:"source"`
	Checkpoint string          `json:"checkpoint"`
	SpriteName string          `json:"sprite_name"`
	Sprite     json.RawMessage `json:"sprite,omitempty"`
}

func runFork(ctx context.Context, s *session) error {
	io := iostreams.FromContext(ctx)
	colorize := io.ColorScheme()

	newName := flag.GetString(ctx, "name")
	if newName != "" {
		if err := validateSpriteName(newName); err != nil {
			return fmt.Errorf("invalid --name: %w", err)
		}
	}

	name, err := s.spriteName(ctx, flag.FirstArg(ctx))
	if err != nil {
		return err
	}

	// Ask first: a Sprites 1 sprite or one with an ephemeral disk has no
	// forks, and checkpointing it for one would be wasted.
	var source struct {
		Backend      string `json:"backend"`
		Organization string `json:"organization"`
		Config       struct {
			EphemeralDisk bool `json:"ephemeral_disk"`
		} `json:"config"`
	}
	if err := s.getJSON(ctx, spritePath(name, ""), &source); err != nil {
		return fmt.Errorf("failed to look up sprite %s: %w", name, err)
	}

	switch {
	case source.Backend == "sprites_1":
		return fmt.Errorf("fork is not available for sprite %s, which runs on Sprites 1", name)
	case source.Config.EphemeralDisk:
		return fmt.Errorf("sprite %s has an ephemeral disk, which is rebuilt at every cold start and can't be checkpointed or forked", name)
	}

	jsonOut := jsonOutput(ctx)
	progress := io.Out
	if jsonOut {
		progress = io.ErrOut
	}

	checkpoint := flag.GetString(ctx, "checkpoint")
	if checkpoint == "" {
		if checkpoint, err = createCheckpoint(ctx, s, name, ""); err != nil {
			return err
		}

		if checkpoint == "" {
			return errors.New("created a checkpoint to fork from, but the Sprites API did not say its ID; pass one with --checkpoint")
		}

		fmt.Fprintf(progress, "Checkpoint %s created\n", colorize.Bold(checkpoint))
	}

	fmt.Fprintf(progress, "Forking sprite %s from checkpoint %s...\n", colorize.Bold(name), colorize.Bold(checkpoint))

	body := map[string]any{"id": checkpoint}
	if newName != "" {
		body["new_sprite_name"] = newName
	}
	if flag.GetBool(ctx, "ephemeral-disk") {
		body["ephemeral_disk"] = true
	}

	forked, err := forkSprite(ctx, s, name, body)
	if err != nil {
		return fmt.Errorf("failed to fork sprite %s: %w", name, err)
	}

	forked.Source, forked.Checkpoint = name, checkpoint

	if flag.GetBool(ctx, "use") {
		org := s.Org
		if org == "" {
			org = source.Organization
		}

		if err := writeSpriteFile(state.WorkingDirectory(ctx), org, forked.SpriteName); err != nil {
			return fmt.Errorf("forked sprite %s, but failed to write the .sprite file: %w", forked.SpriteName, err)
		}
	}

	if jsonOut {
		return writeJSON(io.Out, forked)
	}

	fmt.Fprintf(io.Out, "%s Forked %s into %s (from checkpoint %s)\n",
		colorize.SuccessIcon(), name, colorize.Bold(forked.SpriteName), checkpoint)

	if flag.GetBool(ctx, "use") {
		fmt.Fprintf(io.Out, "Now using sprite %s in this directory\n", forked.SpriteName)
	}

	return nil
}

// forkSprite sends a fork request. The API answers with a stream that ends
// in a "fork" event naming the new sprite, or an error.
func forkSprite(ctx context.Context, s *session, name string, body map[string]any) (*forkJSON, error) {
	resp, err := s.apiStream(ctx, http.MethodPost, spritePath(name, "fork"), body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	var forked *forkJSON

	err = readEvents(resp.Body, func(ev *apiEvent) error {
		switch ev.Type {
		case "error":
			return ev.err()
		case "fork":
			forked = &forkJSON{}
			return ev.decode(forked)
		}

		return nil
	})

	switch {
	case err != nil:
		return nil, err
	case forked == nil || forked.SpriteName == "":
		return nil, errors.New("the Sprites API ended the stream without naming the new sprite")
	}

	return forked, nil
}
