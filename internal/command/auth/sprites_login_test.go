package auth

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/tokens"

	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/spritestate"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/iostreams"
	"gopkg.in/yaml.v3"
)

// These tests run a whole `fly auth login` and `fly auth logout`, through
// SaveToken, for someone who has used the sprites commands: Sprites tokens and
// a default organization are saved. Whatever the Sprites API or the user
// lookup does, the login or logout itself must behave as it did before the
// sprites commands existed.

// How a fake API behaves.
const (
	works   = "works"
	fails   = "fails"
	hangs   = "hangs"
	isDown  = "down"
	user1   = "user-1"
	user2   = "user-2"
	oldFlyT = "fm2_old-login"
)

// fakeAPI serves the Fly.io endpoints a login uses. Its revoke requests go to
// a separate fake Sprites API.
type fakeAPI struct {
	fly     *httptest.Server
	sprites string // the Sprites API URL saved tokens are for

	mu      sync.Mutex
	revokes []string
}

func newFakeAPI(t *testing.T, lookup, spritesMode string) *fakeAPI {
	t.Helper()

	api := &fakeAPI{}

	// A hanging handler waits until the test ends. The servers' cleanups,
	// registered below, wait for handlers, so this one is registered later
	// to run before them.
	stop := make(chan struct{})
	hang := func(r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-stop:
		}
	}
	defer t.Cleanup(func() { close(stop) })

	api.fly = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/cli_sessions/sess1/redeem":
			fmt.Fprint(w, `{"id":"sess1","access_token":"tok123","pkce":true}`)
		case "/graphql":
			switch lookup {
			case fails:
				w.WriteHeader(http.StatusInternalServerError)
			case hangs:
				hang(r)
			default:
				fmt.Fprintf(w, `{"data":{"viewer":{"__typename":"User","id":%q,"email":"someone@example.com"}}}`, lookup)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.fly.Close)
	fly.SetBaseURL(api.fly.URL)

	sprites := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		api.revokes = append(api.revokes, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		api.mu.Unlock()

		switch spritesMode {
		case fails:
			w.WriteHeader(http.StatusInternalServerError)
		case hangs:
			hang(r)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	api.sprites = sprites.URL

	if spritesMode == isDown {
		sprites.Close() // nothing listens at the saved URL
	} else {
		t.Cleanup(sprites.Close)
	}

	return api
}

func (a *fakeAPI) revoked() []string {
	a.mu.Lock()
	defer a.mu.Unlock()

	return append([]string(nil), a.revokes...)
}

// spritesUser saves what a sprites user has: a login, a Sprites token minted
// from it, and a default organization chosen by user-1.
func spritesUser(t *testing.T, api *fakeAPI) string {
	t.Helper()

	dir := logoutTestDir(t)
	t.Setenv("FLY_AGENT_SOCKET_PATH", "") // SaveToken stops the agent; keep it to the scratch dir

	require.NoError(t, config.SetAccessToken(filepath.Join(dir, config.FileName), oldFlyT))
	require.NoError(t, spritestate.Save(dir, &spritestate.State{
		DefaultOrg:     "acme",
		DefaultOrgUser: user1,
		Tokens:         map[string]string{spritestate.TokenKey(api.sprites, "acme"): "sprite-tok"},
	}))

	return dir
}

func shortRevokeTimeout(t *testing.T) {
	t.Helper()

	original := spritestate.RevokeTimeout
	spritestate.RevokeTimeout = 300 * time.Millisecond

	t.Cleanup(func() { spritestate.RevokeTimeout = original })
}

// runCodeLogin runs `fly auth login --code the-code`, the path that ends in
// SaveToken without a browser, and returns its result, output and duration.
func runCodeLogin(t *testing.T, dir, apiURL string, timeout time.Duration) (err error, stdout, stderr string, took time.Duration) {
	t.Helper()

	require.NoError(t, os.WriteFile(filepath.Join(dir, "pending-login.json"),
		[]byte(`{"id":"sess1","verifier":"the-verifier","expires_at":"2999-01-01T00:00:00Z"}`), 0o600))

	fs := pflag.NewFlagSet("login", pflag.ContinueOnError)
	fs.Bool("interactive", false, "")
	for _, name := range []string{"email", "password", "otp", "code"} {
		fs.String(name, "", "")
	}
	require.NoError(t, fs.Set("code", "the-code"))

	streams, _, out, errOut := iostreams.Test()
	ctx, cancel := context.WithTimeout(flag.NewContext(t.Context(), fs), timeout)
	defer cancel()
	ctx = config.NewContext(ctx, &config.Config{APIBaseURL: apiURL, Tokens: new(tokens.Tokens)})
	ctx = state.WithConfigDirectory(ctx, dir)
	ctx = state.WithHostname(ctx, "test-host")
	ctx = iostreams.NewContext(ctx, streams)
	ctx = logger.NewContext(ctx, logger.New(errOut, logger.Info, false))

	start := time.Now()
	err = runLogin(ctx)

	return err, out.String(), errOut.String(), time.Since(start)
}

func savedState(t *testing.T, dir string) *spritestate.State {
	t.Helper()

	st, err := spritestate.Load(dir)
	require.NoError(t, err)

	return st
}

func TestLoginWithSavedSpritesTokens(t *testing.T) {
	for _, tc := range []struct {
		name, sprites, lookup string
		wantWarning           string
		wantDefault           string
	}{
		{"revoked, same user", works, user1, "", "acme"},
		{"revoked, other user", works, user2, "", ""},
		{"sprites API fails", fails, user1, "could not be revoked", "acme"},
		{"sprites API down", isDown, user1, "could not be revoked", "acme"},
		{"sprites API hangs", hangs, user1, "could not be revoked", "acme"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shortRevokeTimeout(t)
			api := newFakeAPI(t, tc.lookup, tc.sprites)
			dir := spritesUser(t, api)

			err, stdout, stderr, took := runCodeLogin(t, dir, api.fly.URL, 20*time.Second)

			// The login works as it always did.
			require.NoError(t, err)
			assert.Contains(t, stdout, "someone@example.com")

			token, readErr := config.ReadAccessToken(filepath.Join(dir, config.FileName))
			require.NoError(t, readErr)
			assert.Equal(t, "tok123", token)

			// A broken Sprites API costs at most the revoke timeout.
			assert.Less(t, took, 5*time.Second)

			// Revoking used the old login, which was still saved then.
			if tc.sprites != isDown {
				require.NotEmpty(t, api.revoked())
				assert.Contains(t, api.revoked()[0], "DELETE /v1/organizations/acme/tokens FlyV1 "+oldFlyT)
			}

			if tc.wantWarning == "" {
				assert.NotContains(t, stderr, "Warning")
			} else {
				assert.Contains(t, stderr, tc.wantWarning)
			}

			// The old tokens are forgotten either way; the default stays only
			// for the user who chose it.
			st := savedState(t, dir)
			assert.Empty(t, st.Tokens)
			assert.Equal(t, tc.wantDefault, st.DefaultOrg)
		})
	}
}

func TestLoginWhenUserLookupFails(t *testing.T) {
	for _, lookup := range []string{fails, hangs} {
		t.Run(lookup, func(t *testing.T) {
			shortRevokeTimeout(t)
			api := newFakeAPI(t, lookup, works)
			dir := spritesUser(t, api)

			// A hanging lookup is cut short by the command's deadline: what
			// matters is what is saved when it ends.
			err, _, _, _ := runCodeLogin(t, dir, api.fly.URL, 3*time.Second)

			// The same failure as before the sprites commands: the token is
			// saved, and the lookup's error is returned.
			require.ErrorContains(t, err, "failed retrieving current user")

			token, readErr := config.ReadAccessToken(filepath.Join(dir, config.FileName))
			require.NoError(t, readErr)
			assert.Equal(t, "tok123", token)

			// Who logged in is unknown, so their default isn't kept.
			st := savedState(t, dir)
			assert.Empty(t, st.DefaultOrg)
			assert.Empty(t, st.Tokens)
		})
	}
}

func TestLogoutWithSavedSpritesTokens(t *testing.T) {
	for _, mode := range []string{works, fails, isDown, hangs} {
		t.Run(mode, func(t *testing.T) {
			shortRevokeTimeout(t)
			api := newFakeAPI(t, user1, mode)
			dir := spritesUser(t, api)

			flyAPI := logoutTestServer(t, `{"data":{"logOut":{"ok":true}}}`)
			ctx, _, stderr := logoutTestContext(t, dir, flyAPI.URL, false)

			start := time.Now()
			require.NoError(t, runLogout(ctx))
			assert.Less(t, time.Since(start), 5*time.Second)

			// The Fly.io login is logged out whatever the Sprites API did.
			token, err := config.ReadAccessToken(filepath.Join(dir, config.FileName))
			require.NoError(t, err)
			assert.Empty(t, token)

			// And nothing Sprites-related is left, default included.
			assert.NoFileExists(t, spritestate.Path(dir))

			if mode == works {
				assert.NotContains(t, stderr.String(), "Warning")
			} else {
				assert.Contains(t, stderr.String(), "could not be revoked")
			}
		})
	}
}

// Without anything Sprites-related saved, login and logout make no extra
// requests and leave no Sprites state.
func TestLoginAndLogoutWithoutSprites(t *testing.T) {
	api := newFakeAPI(t, user1, works)
	dir := logoutTestDir(t)
	t.Setenv("FLY_AGENT_SOCKET_PATH", "")
	require.NoError(t, config.SetAccessToken(filepath.Join(dir, config.FileName), oldFlyT))

	err, _, stderr, _ := runCodeLogin(t, dir, api.fly.URL, 20*time.Second)
	require.NoError(t, err)
	assert.NotContains(t, stderr, "Warning")

	flyAPI := logoutTestServer(t, `{"data":{"logOut":{"ok":true}}}`)
	ctx, _, logoutErr := logoutTestContext(t, dir, flyAPI.URL, false)
	require.NoError(t, runLogout(ctx))
	assert.NotContains(t, logoutErr.String(), "Warning")

	assert.Empty(t, api.revoked())
	assertNoSpritesFiles(t, dir)
}

// assertNoSpritesFiles checks that nothing Sprites-related was created in dir.
func assertNoSpritesFiles(t *testing.T, dir string) {
	t.Helper()

	matches, err := filepath.Glob(filepath.Join(dir, "sprites*"))
	require.NoError(t, err)
	assert.Empty(t, matches, "login and logout must leave no Sprites files for someone who never used Sprites")
	assert.False(t, spritestate.Used(dir))
}

// The previous login is cleared exactly as it was before the sprites
// commands: its token, metrics token, WireGuard state and secrets minimums
// go, settings stay. This pins the one change to the order of things, that
// clearing now happens inside persistAccessToken.
func TestLoginReplacesPreviousLoginExactly(t *testing.T) {
	for _, usedSprites := range []bool{false, true} {
		t.Run(fmt.Sprintf("used sprites %v", usedSprites), func(t *testing.T) {
			api := newFakeAPI(t, user1, works)

			var dir string
			if usedSprites {
				dir = spritesUser(t, api)
			} else {
				dir = logoutTestDir(t)
				t.Setenv("FLY_AGENT_SOCKET_PATH", "")
			}

			cfg := filepath.Join(dir, config.FileName)
			require.NoError(t, os.WriteFile(cfg, []byte(`access_token: `+oldFlyT+`
metrics_token: old-metrics
wire_guard_state:
  personal:
    peerip: fdaa::1
app_secrets_minvers:
  some-app: 3
auto_update: false
send_metrics: false
synthetics_agent: true
`), 0o600))

			err, _, _, _ := runCodeLogin(t, dir, api.fly.URL, 20*time.Second)
			require.NoError(t, err)

			data, err := os.ReadFile(cfg)
			require.NoError(t, err)

			var got map[string]any
			require.NoError(t, yaml.Unmarshal(data, &got))
			delete(got, "last_login") // a timestamp; checked to be set below
			assert.Equal(t, map[string]any{
				"access_token":        "tok123",
				"metrics_token":       "",
				"wire_guard_state":    map[string]any{},
				"app_secrets_minvers": map[string]any{},
				"auto_update":         false,
				"send_metrics":        false,
				"synthetics_agent":    true,
			}, got)
			assert.Contains(t, string(data), "last_login:")

			if !usedSprites {
				assertNoSpritesFiles(t, dir)
			}
		})
	}
}

// Someone who ran a sprites command once but has nothing saved still logs
// in and out cleanly, with no Sprites requests and no warnings.
func TestLoginAndLogoutWithOnlyTheSpritesLock(t *testing.T) {
	api := newFakeAPI(t, user1, works)
	dir := logoutTestDir(t)
	t.Setenv("FLY_AGENT_SOCKET_PATH", "")
	require.NoError(t, config.SetAccessToken(filepath.Join(dir, config.FileName), oldFlyT))
	require.NoError(t, os.WriteFile(spritestate.Path(dir)+".mint.lock", nil, 0o600))

	err, _, stderr, _ := runCodeLogin(t, dir, api.fly.URL, 20*time.Second)
	require.NoError(t, err)
	assert.NotContains(t, stderr, "Warning")

	flyAPI := logoutTestServer(t, `{"data":{"logOut":{"ok":true}}}`)
	ctx, _, logoutErr := logoutTestContext(t, dir, flyAPI.URL, false)
	require.NoError(t, runLogout(ctx))
	assert.NotContains(t, logoutErr.String(), "Warning")
	assert.Empty(t, api.revoked())
}
