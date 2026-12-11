package sprites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

func newSSHKeys() *cobra.Command {
	const (
		short = "Manage the SSH keys authorized for the organization"

		long = `List and revoke the SSH keys authorized to reach the organization's Sprites
control plane and its sprites over SSH. A key is authorized the first time
someone signs in with it.
`
	)

	cmd := command.New("ssh-keys", short, long, nil)
	cmd.Aliases = []string{"ssh-key"}

	cmd.AddCommand(
		newSSHKeysList(),
		newSSHKeysRevoke(),
	)

	return cmd
}

func newSSHKeysList() *cobra.Command {
	const (
		short = "List the organization's SSH keys"

		long = `List the SSH keys authorized for the organization, revoked ones included, with
when each was added and last used.
`
	)

	cmd := newOrgCommand("list [flags]", short, long, runSSHKeysList)
	cmd.Args = cobra.NoArgs
	cmd.Aliases = []string{"ls"}
	cmd.Example = `  fly sprites ssh-keys list
  fly sprites ssh-keys list --json`

	flag.Add(cmd, flag.JSONOutput())

	return cmd
}

// sshKey is the part of an SSH key the list prints as text.
type sshKey struct {
	Fingerprint  string `json:"fingerprint"`
	Title        string `json:"title"`
	CreatedAtMS  int64  `json:"created_at_ms"`
	LastUsedAtMS int64  `json:"last_used_at_ms"`
	RevokedAtMS  int64  `json:"revoked_at_ms"`
}

func runSSHKeysList(ctx context.Context, s *session) error {
	if err := s.requireSprites2Org(ctx, "ssh-keys"); err != nil {
		return err
	}

	ios := iostreams.FromContext(ctx)

	var keys []json.RawMessage

	for token := ""; ; {
		query := url.Values{}
		query.Set("page_size", "100")

		if token != "" {
			query.Set("page_token", token)
		}

		var page struct {
			Data       []json.RawMessage `json:"data"`
			Pagination struct {
				NextPageToken *string `json:"next_page_token"`
			} `json:"pagination"`
		}
		if err := s.getJSON(ctx, "/v1/ssh-keys?"+query.Encode(), &page); err != nil {
			return fmt.Errorf("failed to list SSH keys: %w", err)
		}

		keys = append(keys, page.Data...)

		if page.Pagination.NextPageToken == nil || *page.Pagination.NextPageToken == "" {
			break
		}

		token = *page.Pagination.NextPageToken
	}

	if jsonOutput(ctx) {
		if keys == nil {
			keys = []json.RawMessage{}
		}

		return writeJSON(ios.Out, keys)
	}

	if len(keys) == 0 {
		fmt.Fprintf(ios.Out, "No SSH keys are authorized for organization %s\n", s.orgDisplay())

		return nil
	}

	rows := make([][]string, 0, len(keys))
	for _, raw := range keys {
		var key sshKey
		if err := json.Unmarshal(raw, &key); err != nil {
			return fmt.Errorf("failed to read SSH key: %w", err)
		}

		revoked := ""
		if key.RevokedAtMS > 0 {
			revoked = msTime(key.RevokedAtMS)
		}

		lastUsed := "never"
		if key.LastUsedAtMS > 0 {
			lastUsed = formatAge(time.Since(time.UnixMilli(key.LastUsedAtMS))) + " ago"
		}

		rows = append(rows, []string{key.Fingerprint, key.Title, msTime(key.CreatedAtMS), lastUsed, revoked})
	}

	return render.Table(ios.Out, "", rows, "Fingerprint", "Title", "Added", "Last used", "Revoked")
}

func msTime(ms int64) string {
	if ms <= 0 {
		return ""
	}

	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

func newSSHKeysRevoke() *cobra.Command {
	const (
		short = "Revoke an SSH key"

		long = `Revoke an SSH key by its fingerprint, as 'fly sprites ssh-keys list' shows it.
Sessions open with the key end, and it can no longer sign in.
`
	)

	cmd := newOrgCommand("revoke [flags] <fingerprint>", short, long, runSSHKeysRevoke)
	cmd.Args = cobra.ExactArgs(1)
	cmd.Example = `  fly sprites ssh-keys revoke SHA256:3l0Wq...`

	flag.Add(cmd, flag.Yes(), flag.JSONOutput())

	return cmd
}

func runSSHKeysRevoke(ctx context.Context, s *session) error {
	if err := s.requireSprites2Org(ctx, "ssh-keys"); err != nil {
		return err
	}

	ios := iostreams.FromContext(ctx)

	fingerprint := strings.TrimSpace(flag.FirstArg(ctx))
	if fingerprint == "" {
		return errors.New("a fingerprint is required")
	}

	if !flag.GetYes(ctx) {
		msg := fmt.Sprintf("Revoke SSH key %s in organization %s? Sessions using it end.", fingerprint, s.orgDisplay())

		switch confirmed, err := confirm(ctx, msg, "revoking an SSH key"); {
		case err != nil:
			return err
		case !confirmed:
			printCancelled(ctx)
			return nil
		}
	}

	resp, err := s.apiStream(ctx, http.MethodPost, "/v1/ssh-keys/revoke", map[string]string{"fingerprint": fingerprint})
	if err != nil {
		return fmt.Errorf("failed to revoke SSH key: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	var key json.RawMessage

	err = readEvents(resp.Body, func(ev *apiEvent) error {
		switch ev.Type {
		case "error":
			return streamError(ev)
		case "ssh_key":
			key = ev.Raw
		}

		return nil
	})

	switch {
	case err != nil:
		return fmt.Errorf("failed to revoke SSH key %s: %w", fingerprint, err)
	case key == nil:
		return errors.New("failed to revoke SSH key: the Sprites API ended the stream without a result")
	}

	if jsonOutput(ctx) {
		var fields map[string]any
		if err := json.Unmarshal(key, &fields); err != nil {
			return err
		}

		delete(fields, "type")

		return writeJSON(ios.Out, fields)
	}

	fmt.Fprintf(ios.Out, "%s Revoked SSH key %s\n", ios.ColorScheme().SuccessIcon(), fingerprint)

	return nil
}
