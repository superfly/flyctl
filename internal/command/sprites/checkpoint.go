package sprites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"
	sprites "github.com/superfly/sprites-go"

	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

func newCheckpoint() *cobra.Command {
	const (
		short = "Save and restore a sprite's filesystem state"

		long = `Manage checkpoints, which capture a sprite's writable filesystem overlay.

Restoring a checkpoint replaces the current filesystem state with the
checkpoint's and restarts the sprite's environment. Create a checkpoint first
if you have work you want to keep.
`
	)

	cmd := command.New("checkpoint", short, long, nil)
	cmd.Aliases = []string{"checkpoints"}

	cmd.AddCommand(
		newCheckpointCreate(),
		newCheckpointList(),
		newCheckpointInfo(),
		newCheckpointDelete(),
		newCheckpointRestore(),
	)

	return cmd
}

func newCheckpointCreate() *cobra.Command {
	const (
		short = "Create a checkpoint"

		long = `Save the sprite's current writable filesystem state as a new checkpoint,
which 'fly sprites restore' can roll back to later. Use --comment to say what
the checkpoint holds.

Checkpoints are named v1, v2 and so on, unless you give an ID of your own: it
starts with a letter or digit, then letters, digits, '_', '.', ':' or '-', up
to 128 bytes, and doesn't start with "cp:". An ID can't be reused. Naming a
checkpoint needs a Sprites 2 sprite.
`
	)

	cmd := newCommand("create [flags] [checkpoint-id]", short, long, runCheckpointCreate)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = `  fly sprites checkpoint create
  fly sprites checkpoint create before-upgrade --comment "before the Postgres upgrade"`

	flag.Add(cmd,
		flag.YesNoop(),
		flag.JSONOutput(),
		flag.String{
			Name:        "comment",
			Description: "A comment describing this checkpoint",
		},
	)

	return cmd
}

// progressStream is the common shape of checkpoint and restore progress
// streams.
type progressStream interface {
	Next() (*sprites.StreamMessage, error)
	Close() error
}

// consumeProgress reads a checkpoint or restore stream to its end. The
// operation only counts as done when the server says so: a stream that ends
// early may have been cut off mid-operation.
func consumeProgress(stream progressStream, what string, handle func(*sprites.StreamMessage)) error {
	defer stream.Close() //nolint:errcheck

	for {
		msg, err := stream.Next()
		switch {
		case errors.Is(err, io.EOF):
			return fmt.Errorf("the connection closed before the %s was confirmed; check its state before retrying", what)
		case err != nil:
			return fmt.Errorf("failed to read %s progress: %w", what, err)
		}

		switch msg.Type {
		case "complete":
			return nil
		case "error":
			if msg.Error != "" {
				return fmt.Errorf("%s failed: %s", what, msg.Error)
			}

			return fmt.Errorf("%s failed", what)
		default:
			handle(msg)
		}
	}
}

// ndjsonStream reads a stream of progress messages, one JSON object per
// line, from an API response body.
type ndjsonStream struct {
	body io.ReadCloser
	dec  *json.Decoder
}

// Next returns the next message, or io.EOF at the end of the stream.
func (n *ndjsonStream) Next() (*sprites.StreamMessage, error) {
	var msg sprites.StreamMessage
	if err := n.dec.Decode(&msg); err != nil {
		return nil, err
	}

	return &msg, nil
}

// Close closes the response body.
func (n *ndjsonStream) Close() error {
	return n.body.Close()
}

// checkpointResultJSON is what the checkpoint commands that change something
// print with --json.
type checkpointResultJSON struct {
	Sprite     string `json:"sprite"`
	Checkpoint string `json:"checkpoint,omitempty"`
}

func runCheckpointCreate(ctx context.Context, s *session) error {
	io := iostreams.FromContext(ctx)
	colorize := io.ColorScheme()

	name, err := s.spriteName(ctx, "")
	if err != nil {
		return err
	}

	id := flag.FirstArg(ctx)
	if id != "" {
		// A Sprites 1 sprite would ignore the ID and take the next vN.
		if err := s.requireSprites2(ctx, name, "naming a checkpoint"); err != nil {
			return err
		}
	}

	id, err = createCheckpoint(ctx, s, name, id, flag.GetString(ctx, "comment"))
	if err != nil {
		return err
	}

	if jsonOutput(ctx) {
		return writeJSON(io.Out, checkpointResultJSON{Sprite: name, Checkpoint: id})
	}

	if id == "" {
		fmt.Fprintf(io.Out, "%s Checkpoint created\n", colorize.SuccessIcon())
		return nil
	}

	fmt.Fprintf(io.Out, "%s Checkpoint %s created\n", colorize.SuccessIcon(), colorize.Bold(id))
	fmt.Fprintf(io.Out, "Restore with: fly sprites restore %s\n", id)

	return nil
}

// createCheckpoint checkpoints the sprite, naming the checkpoint id unless
// id is "", and returns the new checkpoint's ID as the server reports it.
// When the server reports none, that is id, which may be "". Progress goes
// to stderr.
func createCheckpoint(ctx context.Context, s *session, name, id, comment string) (string, error) {
	// The SDK's request takes no ID, so this one is built here.
	body := map[string]any{}
	if id != "" {
		body["id"] = id
	}
	if comment != "" {
		body["comment"] = comment
	}

	resp, err := s.apiStream(ctx, http.MethodPost, spritePath(name, "checkpoint"), body)
	if err != nil {
		return "", fmt.Errorf("failed to create checkpoint: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	stream := &ndjsonStream{body: resp.Body, dec: json.NewDecoder(resp.Body)}

	progress := progressOut(ctx)
	fmt.Fprintln(progress, "Creating checkpoint...")

	err = consumeProgress(stream, "checkpoint", func(msg *sprites.StreamMessage) {
		switch msg.Type {
		case "info":
			// The server reports the new checkpoint's ID in an info line.
			if rest, ok := strings.CutPrefix(msg.Data, "  ID: "); ok {
				id = strings.TrimSpace(rest)
			}
		case "stderr":
			fmt.Fprintln(progress, msg.Data)
		}
	})

	return id, err
}

func newCheckpointList() *cobra.Command {
	const (
		short = "List checkpoints"

		long = `List a sprite's checkpoints, newest first, with when each was created and
its comment. Automatic checkpoints are left out unless --include-auto is set.
`
	)

	cmd := newCommand("list [flags]", short, long, runCheckpointList)
	cmd.Args = cobra.NoArgs
	cmd.Aliases = []string{"ls"}

	flag.Add(cmd,
		flag.JSONOutput(),
		flag.String{
			Name:        "history",
			Description: "Only list checkpoints with this version in their history",
		},
		flag.Bool{
			Name:        "include-auto",
			Description: "Include automatically created checkpoints",
		},
	)

	return cmd
}

func runCheckpointList(ctx context.Context, s *session) error {
	io := iostreams.FromContext(ctx)

	name, err := s.spriteName(ctx, "")
	if err != nil {
		return err
	}

	checkpoints, err := s.Client.ListCheckpointsWithOptions(ctx, name, sprites.ListCheckpointsOptions{
		HistoryFilter: flag.GetString(ctx, "history"),
		IncludeAuto:   flag.GetBool(ctx, "include-auto"),
	})
	if err != nil {
		return fmt.Errorf("failed to list checkpoints: %w", err)
	}

	if jsonOutput(ctx) {
		if checkpoints == nil {
			checkpoints = []*sprites.Checkpoint{}
		}

		return writeJSON(io.Out, checkpoints)
	}

	if len(checkpoints) == 0 {
		fmt.Fprintln(io.Out, "No checkpoints found.")
		return nil
	}

	rows := make([][]string, len(checkpoints))
	for i, cp := range checkpoints {
		id := cp.ID

		switch {
		case cp.ID == "Current":
			id = "Current (active)"
		case cp.IsAuto:
			id += " (auto)"
		}

		rows[i] = []string{id, cp.CreateTime.Format("2006-01-02 15:04:05"), cp.Comment}
	}

	return render.Table(io.Out, "", rows, "ID", "Created", "Comment")
}

func newCheckpointInfo() *cobra.Command {
	const (
		short = "Show a checkpoint's details"

		long = `Show when a checkpoint was created, its comment, and the history of
versions it was built from.
`
	)

	cmd := newCommand("info [flags] <version-id>", short, long, runCheckpointInfo)
	cmd.Args = cobra.ExactArgs(1)
	cmd.Example = `  fly sprites checkpoint info v2`

	flag.Add(cmd, flag.JSONOutput())

	return cmd
}

func runCheckpointInfo(ctx context.Context, s *session) error {
	io := iostreams.FromContext(ctx)

	name, err := s.spriteName(ctx, "")
	if err != nil {
		return err
	}

	cp, err := s.Client.GetCheckpoint(ctx, name, flag.FirstArg(ctx))
	if err != nil {
		return fmt.Errorf("failed to get checkpoint info: %w", err)
	}

	if jsonOutput(ctx) {
		return writeJSON(io.Out, cp)
	}

	fmt.Fprintf(io.Out, "ID: %s\n", cp.ID)
	fmt.Fprintf(io.Out, "Created: %s\n", cp.CreateTime.Format(time.RFC3339))

	if strings.TrimSpace(cp.Comment) != "" {
		fmt.Fprintf(io.Out, "Comment: %s\n", cp.Comment)
	}

	if len(cp.History) == 0 {
		fmt.Fprintln(io.Out, "History: (none)")
		return nil
	}

	fmt.Fprintln(io.Out, "History:")
	for _, entry := range cp.History {
		fmt.Fprintf(io.Out, "  %s\n", entry)
	}

	return nil
}

func newCheckpointDelete() *cobra.Command {
	const (
		short = "Delete a checkpoint"

		long = `Permanently delete a checkpoint, which can then no longer be restored. The
active checkpoint cannot be deleted. Asks for confirmation unless --yes is set.
`
	)

	cmd := newCommand("delete [flags] <version-id>", short, long, runCheckpointDelete)
	cmd.Args = cobra.ExactArgs(1)
	cmd.Aliases = []string{"rm"}
	cmd.Example = `  fly sprites checkpoint delete v3
  fly sprites checkpoint delete --yes v3`

	flag.Add(cmd, flag.Yes(), flag.JSONOutput())

	return cmd
}

func runCheckpointDelete(ctx context.Context, s *session) error {
	io := iostreams.FromContext(ctx)
	colorize := io.ColorScheme()

	name, err := s.spriteName(ctx, "")
	if err != nil {
		return err
	}

	id := flag.FirstArg(ctx)

	if !flag.GetYes(ctx) {
		msg := fmt.Sprintf("Delete checkpoint %s of sprite %s? It cannot be restored afterwards.", id, name)

		switch confirmed, err := confirm(ctx, msg, "deleting a checkpoint"); {
		case err != nil:
			return err
		case !confirmed:
			printCancelled(ctx)
			return nil
		}
	}

	resp, err := s.request(ctx, http.MethodDelete,
		"/v1/sprites/"+url.PathEscape(name)+"/checkpoints/"+url.PathEscape(id))
	if err != nil {
		return fmt.Errorf("failed to delete checkpoint: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent:
		if jsonOutput(ctx) {
			return writeJSON(io.Out, checkpointResultJSON{Sprite: name, Checkpoint: id})
		}

		fmt.Fprintf(io.Out, "%s Checkpoint %s deleted\n", colorize.SuccessIcon(), colorize.Bold(id))

		return nil
	case http.StatusNotFound:
		return fmt.Errorf("checkpoint %s not found", id)
	case http.StatusConflict:
		return flyerr.WithSuggestion(
			fmt.Errorf("cannot delete checkpoint %s: it is the active checkpoint", id),
			"Restore a different checkpoint first, then delete this one.",
		)
	default:
		return responseError(resp)
	}
}

// responseError turns an unexpected API response into an error.
func responseError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

	if apiErr := sprites.ParseAPIError(resp, body); apiErr != nil {
		return apiErr
	}

	return fmt.Errorf("the Sprites API returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
}

const restoreLong = `Restore a sprite's filesystem from a checkpoint.

Restoring replaces the sprite's writable filesystem overlay with the state in
the checkpoint and restarts its environment, which ends active sessions. The
current state cannot be recovered afterwards unless you checkpoint it first:

  fly sprites checkpoint create --comment "before rollback"
  fly sprites restore v1

It asks for confirmation unless --yes is set.
`

func newCheckpointRestore() *cobra.Command {
	cmd := newCommand("restore [flags] <version-id>", "Restore from a checkpoint", restoreLong, runRestore)
	cmd.Args = cobra.ExactArgs(1)

	flag.Add(cmd, flag.Yes(), flag.JSONOutput())

	return cmd
}

func newRestore() *cobra.Command {
	cmd := newCommand("restore [flags] <version-id>", "Restore a sprite from a checkpoint", restoreLong, runRestore)
	cmd.Args = cobra.ExactArgs(1)
	cmd.Example = `  fly sprites restore v1
  fly sprites restore -o my-org -s my-sprite --yes v2`

	flag.Add(cmd, flag.Yes(), flag.JSONOutput())

	return cmd
}

func runRestore(ctx context.Context, s *session) error {
	io := iostreams.FromContext(ctx)
	colorize := io.ColorScheme()

	name, err := s.spriteName(ctx, "")
	if err != nil {
		return err
	}

	id := flag.FirstArg(ctx)

	if !flag.GetYes(ctx) {
		msg := fmt.Sprintf("Restore sprite %s to checkpoint %s? Its current filesystem is replaced and its sessions end.", name, id)

		switch confirmed, err := confirm(ctx, msg, "restoring a checkpoint"); {
		case err != nil:
			return err
		case !confirmed:
			printCancelled(ctx)
			return nil
		}
	}

	stream, err := s.Client.RestoreCheckpoint(ctx, name, id)
	if err != nil {
		return fmt.Errorf("failed to restore checkpoint: %w", err)
	}

	progress := progressOut(ctx)
	fmt.Fprintf(progress, "Restoring checkpoint %s...\n", id)

	err = consumeProgress(stream, "restore", func(msg *sprites.StreamMessage) {
		switch msg.Type {
		case "stderr":
			fmt.Fprintln(progress, msg.Data)
		case "warning":
			fmt.Fprintf(io.ErrOut, "Warning: %s\n", msg.Data)
		}
	})
	if err != nil {
		return err
	}

	if jsonOutput(ctx) {
		return writeJSON(io.Out, checkpointResultJSON{Sprite: name, Checkpoint: id})
	}

	fmt.Fprintf(io.Out, "%s Restored to checkpoint %s\n", colorize.SuccessIcon(), colorize.Bold(id))

	return nil
}
