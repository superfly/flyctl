// Package spritestate stores what the sprites commands remember between runs:
// the default organization and the Sprites API token minted for each
// organization. It is a separate package so that `fly auth logout` can clear
// it without importing the sprites commands.
package spritestate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/superfly/flyctl/internal/filemu"
)

const fileName = "sprites.json"

// State is the content of the sprites state file.
type State struct {
	// DefaultOrg is the organization used when none is specified.
	DefaultOrg string `json:"default_org,omitempty"`

	// DefaultOrgUser is the ID of the Fly.io user who chose DefaultOrg. A
	// login as that same user keeps the default; any other login drops it.
	DefaultOrgUser string `json:"default_org_user,omitempty"`

	// Tokens holds Sprites API tokens keyed by TokenKey.
	Tokens map[string]string `json:"tokens,omitempty"`
}

// Path returns the state file's location inside the flyctl config directory.
func Path(configDir string) string {
	return filepath.Join(configDir, fileName)
}

// TokenKey identifies a token by the API it is for and the organization it
// belongs to.
func TokenKey(apiURL, org string) string {
	return apiURL + "|" + org
}

// ErrCorrupt reports that the state file could not be parsed. Load moves such
// a file aside, so that saving doesn't overwrite tokens that may still be
// valid, and returns an empty state along with the error. Callers can warn
// and carry on.
var ErrCorrupt = errors.New("the saved Sprites state could not be read")

// Load reads the state file. A missing file is an empty state.
func Load(configDir string) (*State, error) {
	st := &State{}

	data, err := os.ReadFile(Path(configDir))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return st, nil
	case err != nil:
		return nil, err
	}

	if err := json.Unmarshal(data, st); err != nil {
		// Start over rather than block every sprites command, but keep the
		// file: the tokens in it may still be valid and need revoking.
		aside := fmt.Sprintf("%s.corrupt-%s", Path(configDir), time.Now().Format("20060102-150405.000"))

		switch renameErr := os.Rename(Path(configDir), aside); {
		case errors.Is(renameErr, fs.ErrNotExist):
			// Another command moved it aside first.
			return &State{}, nil
		case renameErr != nil:
			return nil, fmt.Errorf("%w (%v), and moving it aside failed: %w", ErrCorrupt, err, renameErr)
		}

		return &State{}, fmt.Errorf(
			"%w (%v), so it was moved to %s. Any Sprites tokens in it may still be valid; revoke them in the Sprites dashboard",
			ErrCorrupt, err, aside)
	}

	return st, nil
}

// Save writes the state file with owner-only permissions, since it holds
// tokens. It replaces the file in one step, so a reader never sees it half
// written.
func Save(configDir string, st *State) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}

	// CreateTemp makes the file owner-only and gives each writer its own.
	tmp, err := os.CreateTemp(configDir, fileName+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck

	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}

	if err != nil {
		return err
	}

	return os.Rename(tmp.Name(), Path(configDir))
}

// How long to wait for the two locks. Saving state is quick, but several
// commands may be queued for it; minting a token involves a network request.
const (
	updateWait = 10 * time.Second
	mintWait   = time.Minute

	// A login change has already happened by the time it takes the mint
	// lock, so it waits only briefly before going ahead without it.
	loginWait = 10 * time.Second
)

// lock takes an exclusive lock on path, waiting up to wait for whoever holds
// it.
func lock(ctx context.Context, path string, wait time.Duration) (unlock func(), err error) {
	unlockFile, err := filemu.LockFor(ctx, path, wait)
	if err != nil {
		return nil, err
	}

	return func() { _ = unlockFile() }, nil
}

// Update applies fn to the current state and saves the result, holding a lock
// so that concurrent sprites commands do not drop each other's changes.
func Update(ctx context.Context, configDir string, fn func(*State)) error {
	unlock, err := lock(ctx, Path(configDir)+".lock", updateWait)
	if err != nil {
		return fmt.Errorf("timed out waiting for another sprites command to finish saving its state: %w", err)
	}
	defer unlock()

	// A corrupt file has been moved aside, so saving doesn't lose it; still
	// report it, after saving.
	st, loadErr := Load(configDir)
	if loadErr != nil && !errors.Is(loadErr, ErrCorrupt) {
		return loadErr
	}

	fn(st)

	if err := Save(configDir, st); err != nil {
		return err
	}

	return loadErr
}

// LockMint serializes cached token reads and minting with login and logout.
// A login change holds it through both clearing state and saving the login,
// so an in-flight mint cannot repopulate state after it has been cleared.
// It is separate from Update's lock, allowing the holder to save state.
func LockMint(ctx context.Context, configDir string) (unlock func(), err error) {
	unlock, err = lock(ctx, Path(configDir)+".mint.lock", mintWait)
	if err != nil {
		return nil, fmt.Errorf("timed out waiting for another sprites command to finish signing in: %w", err)
	}

	return unlock, nil
}

// LockMintForLogin is LockMint for login and logout, which wait less: the
// caller warns and goes ahead without the lock rather than fail the login
// change over Sprites state.
func LockMintForLogin(ctx context.Context, configDir string) (unlock func(), err error) {
	unlock, err = lock(ctx, Path(configDir)+".mint.lock", loginWait)
	if err != nil {
		return nil, fmt.Errorf("another sprites command is signing in: %w", err)
	}

	return unlock, nil
}

// Used reports whether the sprites commands have ever run with this config
// directory: whether the state file or the mint lock, which a sprites command
// takes before it saves anything, exists. Login and logout skip all Sprites
// work when it is false, so they are unchanged for people who never use
// Sprites. Anything but a definite "not there" counts as used, so that the
// cleanup is attempted rather than skipped.
func Used(configDir string) bool {
	for _, path := range []string{Path(configDir), Path(configDir) + ".mint.lock"} {
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}

	return false
}

// Clear removes the state file. A missing file is not an error.
func Clear(configDir string) error {
	if err := os.Remove(Path(configDir)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	return nil
}
