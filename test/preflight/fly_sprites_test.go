//go:build integration
// +build integration

package preflight

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/tokens"

	"github.com/superfly/flyctl/test/preflight/testlib"
)

// staleSpriteAge is how old a preflight sprite must be before
// sweepStaleSprites destroys it, well past how long this test runs, so a
// concurrent run's sprite is never touched.
const staleSpriteAge = 30 * time.Minute

// TestSprites runs a sprite through the commands that talk to the Sprites
// API in different ways: REST (create, list, info, checkpoints), the exec
// WebSocket (exec, with its exit status relayed) and the filesystem API
// (file push and pull). The unit tests cover the same commands against an
// in-memory fake; this checks them against the real service.
//
// The test env passes its token in FLY_ACCESS_TOKEN, so every command also
// exchanges it for a Sprites API token and revokes that when it exits.
//
// The org decides which kind of sprite it gets. With
// FLY_PREFLIGHT_TEST_SPRITES_2=true the test fails unless it got a Sprites 2
// one, so that an org or token set up wrong can't pass for coverage of it.
func TestSprites(t *testing.T) {
	f := testlib.NewTestEnvFromEnv(t)
	if f.VMSize != "" {
		t.Skip("sprites have no VM size to vary")
	}

	wantSprites2 := os.Getenv("FLY_PREFLIGHT_TEST_SPRITES_2") == "true"

	// Sprites commands mint their API token from a macaroon. A user token
	// (fo1_) can't do that, so the test can't run with one.
	if len(tokens.Parse(os.Getenv("FLY_PREFLIGHT_TEST_ACCESS_TOKEN")).GetMacaroonTokens()) == 0 {
		if wantSprites2 {
			t.Fatal("sprites commands need a macaroon token, and FLY_PREFLIGHT_TEST_ACCESS_TOKEN has none")
		}
		t.Skip("sprites commands need a macaroon token, and FLY_PREFLIGHT_TEST_ACCESS_TOKEN has none")
	}

	org := f.OrgSlug()

	sweepStaleSprites(f, org)

	name := f.CreateRandomSpriteName()
	target := "-s " + name + " -o " + org

	if !t.Run("create", func(t *testing.T) {
		f := f.WithTest(t)
		var created map[string]any
		f.Fly("sprites create %s -o %s --json", name, org).StdOutJSON(&created)
		assert.Equal(t, name, created["name"])
	}) {
		return
	}

	t.Run("list and info", func(t *testing.T) {
		f := f.WithTest(t)
		var list struct {
			Sprites []struct {
				Name string `json:"name"`
			} `json:"sprites"`
		}
		f.Fly("sprites list -o %s --prefix %s --json", org, name).StdOutJSON(&list)
		require.Len(t, list.Sprites, 1)
		assert.Equal(t, name, list.Sprites[0].Name)

		var info struct {
			Name      string          `json:"name"`
			URL       string          `json:"url"`
			Discovery json.RawMessage `json:"discovery"`
		}
		res := f.Fly("sprites info %s -o %s --json", name, org)
		res.StdOutJSON(&info)
		assert.Equal(t, name, info.Name)
		assert.NotEmpty(t, info.URL)

		// Only Sprites 2 has discovery.
		f.Logf("testing a Sprites 2 sprite: %t", info.Discovery != nil)
		if wantSprites2 {
			require.NotNil(t, info.Discovery, "%s did not create a Sprites 2 sprite, or its discovery could not be read: %s", org, res.StdErrString())
		}
	})

	t.Run("exec relays output and exit status", func(t *testing.T) {
		f := f.WithTest(t)
		res := f.Fly("sprites exec %s -- uname -s", target)
		assert.Equal(t, "Linux", strings.TrimSpace(res.StdOutString()))

		// A non-zero remote exit status becomes flyctl's, with the remote
		// command's output on the matching streams and no flyctl error added.
		// stderr may carry unrelated flyctl warnings, so it isn't compared
		// whole.
		res = f.FlyAllowExitFailure(`sprites exec %s -- sh -c "echo out; echo err >&2; exit 7"`, target)
		assert.Equal(t, 7, res.ExitCode(), "stderr: %s", res.StdErrString())
		assert.Equal(t, "out", strings.TrimSpace(res.StdOutString()))
		assert.Contains(t, res.StdErrString(), "err")
		assert.NotContains(t, res.StdErrString(), "Error:")
	})

	t.Run("file push and pull", func(t *testing.T) {
		f := f.WithTest(t)
		// Large enough to take more than one write, and random so nothing
		// along the way can compress or dedupe it.
		data := make([]byte, 3<<20)
		_, err := rand.Read(data)
		require.NoError(t, err)

		sum := sha256.Sum256(data)
		want := hex.EncodeToString(sum[:])

		local := filepath.Join(f.WorkDir(), "upload.bin")
		require.NoError(t, os.WriteFile(local, data, 0o644))

		f.Fly("sprites file push %s %s /tmp/preflight.bin", target, local)

		res := f.Fly("sprites exec %s -- sha256sum /tmp/preflight.bin", target)
		assert.Equal(t, want, strings.Fields(res.StdOutString())[0], "the sprite's copy differs")

		pulled := filepath.Join(f.WorkDir(), "pulled.bin")
		f.Fly("sprites file pull %s /tmp/preflight.bin %s", target, pulled)

		got, err := os.ReadFile(pulled)
		require.NoError(t, err)
		assert.True(t, bytes.Equal(data, got), "the pulled copy differs")
	})

	// On Sprites 2 this is over the most the file API takes in one write, so it
	// goes up in parts that are joined in the sprite.
	t.Run("large file push", func(t *testing.T) {
		f := f.WithTest(t)

		// The org decides which kind of sprite it gets, so say which one this
		// covered. Only Sprites 2 has discovery.
		var info struct {
			Discovery json.RawMessage `json:"discovery"`
		}
		f.Fly("sprites info %s -o %s --json", name, org).StdOutJSON(&info)
		f.Logf("pushing to a Sprites 2 sprite: %t", info.Discovery != nil)

		data := make([]byte, 40<<20+1)
		_, err := rand.Read(data)
		require.NoError(t, err)

		sum := sha256.Sum256(data)
		local := filepath.Join(f.WorkDir(), "large.bin")
		require.NoError(t, os.WriteFile(local, data, 0o755))

		f.Fly(`sprites exec %s -- sh -c "mkdir /tmp/large && echo old > /tmp/large/file"`, target)
		f.Fly("sprites file push %s %s /tmp/large/file", target, local)

		res := f.Fly("sprites exec %s -- sha256sum /tmp/large/file", target)
		assert.Equal(t, hex.EncodeToString(sum[:]), strings.Fields(res.StdOutString())[0], "the sprite's copy differs")

		res = f.Fly("sprites exec %s -- stat -c %%a /tmp/large/file", target)
		assert.Equal(t, "755", strings.TrimSpace(res.StdOutString()))

		res = f.Fly("sprites exec %s -- ls -A /tmp/large", target)
		assert.Equal(t, "file", strings.TrimSpace(res.StdOutString()), "the push left parts behind")
	})

	t.Run("checkpoint and restore", func(t *testing.T) {
		f := f.WithTest(t)
		f.Fly(`sprites exec %s -- sh -c "echo before > /home/sprite/marker"`, target)

		var checkpoint struct {
			Checkpoint string `json:"checkpoint"`
		}
		f.Fly("sprites checkpoint create %s --json", target).StdOutJSON(&checkpoint)
		require.NotEmpty(t, checkpoint.Checkpoint)

		f.Fly(`sprites exec %s -- sh -c "echo after > /home/sprite/marker"`, target)

		// Without a terminal, restoring needs --yes.
		res := f.FlyAllowExitFailure("sprites restore %s %s", checkpoint.Checkpoint, target)
		assert.NotEqual(t, 0, res.ExitCode())
		assert.Contains(t, res.StdErrString(), "--yes")

		f.Fly("sprites restore %s %s --yes", checkpoint.Checkpoint, target)

		res = f.Fly("sprites exec %s -- cat /home/sprite/marker", target)
		assert.Equal(t, "before", strings.TrimSpace(res.StdOutString()))
	})

	t.Run("destroy", func(t *testing.T) {
		f := f.WithTest(t)
		var destroyed struct {
			Destroyed bool `json:"destroyed"`
		}
		f.Fly("sprites destroy %s -o %s --yes --json", name, org).StdOutJSON(&destroyed)
		assert.True(t, destroyed.Destroyed)

		// Sprites 2 cleans up in the background once it has accepted the
		// destroy, and reports the sprite as deleting until it is gone.
		res := f.FlyAllowExitFailure("sprites info %s -o %s --json", name, org)
		if res.ExitCode() == 0 {
			var info struct {
				Status string `json:"status"`
			}
			res.StdOutJSON(&info)
			require.Equal(t, "deleting", info.Status, "the sprite is still there after destroy")
		}

		require.EventuallyWithT(t, func(c *assert.CollectT) {
			res := f.Collect(c).FlyAllowExitFailure("sprites info %s -o %s", name, org)
			assert.NotEqual(c, 0, res.ExitCode(), "the sprite is still there after destroy")
			assert.Contains(c, res.StdErrString(), "sprite not found")
		}, 2*time.Minute, 2*time.Second)
	})
}

// sweepStaleSprites destroys preflight sprites that runs killed before their
// cleanup left behind, since the org can only run so many at once. The
// scheduled preflight cleanup uses the released flyctl, which may not have
// the sprites commands yet, so the sweep is done here with the flyctl under
// test. It is best effort: a failure doesn't fail the test.
func sweepStaleSprites(f *testlib.FlyctlTestEnv, org string) {
	res := f.FlyBestEffort(time.Minute, "sprites list -o %s --prefix preflight- --json", org)
	if res.ExitCode() != 0 {
		f.Logf("listing preflight sprites to sweep failed: %s", res.StdErrString())
		return
	}

	var list struct {
		Sprites []struct {
			Name      string    `json:"name"`
			CreatedAt time.Time `json:"created_at"`
		} `json:"sprites"`
	}
	if err := json.Unmarshal(res.StdOut().Bytes(), &list); err != nil {
		f.Logf("reading preflight sprites to sweep failed: %v", err)
		return
	}

	for _, sprite := range list.Sprites {
		if sprite.CreatedAt.IsZero() || time.Since(sprite.CreatedAt) < staleSpriteAge {
			continue
		}

		f.Logf("destroying stale preflight sprite %s, created %s", sprite.Name, sprite.CreatedAt)
		f.FlyBestEffort(time.Minute, "sprites destroy --yes %s -o %s", sprite.Name, org)
	}
}
