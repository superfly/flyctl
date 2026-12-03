package webauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/spritestate"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/iostreams"
)

// headlessContext sets up a run without a terminal, the way a coding agent
// runs flyctl: stdin is not a TTY, no CI markers are set, no browser opens,
// and the config directory is a scratch one.
func headlessContext(t *testing.T) (context.Context, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()

	for _, key := range []string{"CI", "GITHUB_ACTIONS", "CONTINUOUS_INTEGRATION", "BUILD_NUMBER", "RUN_ID"} {
		t.Setenv(key, "") // restores the original value after the test
		os.Unsetenv(key)
	}
	t.Setenv("PATH", t.TempDir()) // no open/xdg-open to start a browser

	dir := t.TempDir()
	t.Chdir(dir) // the config lock file lands in the working directory under tests

	ios, _, out, errOut := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), ios)
	ctx = logger.NewContext(ctx, logger.New(ios.ErrOut, logger.Info, false))
	ctx = state.WithHostname(ctx, "test-host")
	ctx = state.WithConfigDirectory(ctx, dir)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	t.Cleanup(cancel)

	return ctx, out, errOut
}

// loginServer fakes the CLI session endpoints: it records the create request
// and redeems "the-code" for "tok123" when the verifier matches the challenge.
type loginServer struct {
	*httptest.Server
	created chan struct{}

	mu   sync.Mutex
	args map[string]any
}

func newLoginServer(t *testing.T) *loginServer {
	t.Helper()

	s := &loginServer{created: make(chan struct{})}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/cli_sessions":
			if err := json.NewDecoder(r.Body).Decode(&s.args); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id":"sess1","auth_url":"https://fly.example/app/auth/cli/sess1","pkce":true}`)
			close(s.created)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/cli_sessions/sess1/redeem":
			var body struct {
				Code         string `json:"code"`
				CodeVerifier string `json:"code_verifier"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			sum := sha256.Sum256([]byte(body.CodeVerifier))
			if body.Code != "the-code" || base64.RawURLEncoding.EncodeToString(sum[:]) != s.args["code_challenge"] {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"error":"invalid_code"}`)
				return
			}
			fmt.Fprint(w, `{"id":"sess1","access_token":"tok123","pkce":true}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	fly.SetBaseURL(s.URL)

	return s
}

func (s *loginServer) waitCreated(t *testing.T, ctx context.Context) {
	t.Helper()

	select {
	case <-s.created:
	case <-ctx.Done():
		t.Fatal("no login session was started")
	}
}

// approve plays the browser on this machine: it calls back on the CLI's
// loopback port with the completion code.
func (s *loginServer) approve(t *testing.T, ctx context.Context) {
	t.Helper()

	s.waitCreated(t, ctx)

	s.mu.Lock()
	callback := fmt.Sprintf("http://127.0.0.1:%v/callback?code=the-code&state=%s", s.args["redirect_port"], url.QueryEscape(fmt.Sprint(s.args["state"])))
	s.mu.Unlock()

	res, err := http.Get(callback)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
}

// waitForPendingLogin polls until RunWebLogin has saved its pending login.
func waitForPendingLogin(t *testing.T, path string) pendingLogin {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for {
		p, err := loadPendingLogin(path)
		if err == nil {
			return p
		}
		if time.Now().After(deadline) {
			t.Fatalf("no pending login saved: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func awaitLogin(t *testing.T, ctx context.Context, done <-chan waitResult) waitResult {
	t.Helper()

	select {
	case r := <-done:
		return r
	case <-ctx.Done():
		t.Fatal("login did not finish")

		return waitResult{}
	}
}

func TestRunWebLoginHeadless(t *testing.T) {
	ctx, out, errOut := headlessContext(t)
	pendingPath := filepath.Join(state.ConfigDirectory(ctx), "pending-login.json")
	s := newLoginServer(t)

	done := make(chan waitResult, 1)
	go func() {
		token, err := RunWebLogin(ctx, false)
		done <- waitResult{token, err}
	}()

	// While it waits for approval, the session is saved for `fly auth login --code`.
	s.waitCreated(t, ctx)
	pending := waitForPendingLogin(t, pendingPath)
	sum := sha256.Sum256([]byte(pending.Verifier))
	s.mu.Lock()
	challenge := s.args["code_challenge"]
	s.mu.Unlock()
	if pending.ID != "sess1" || base64.RawURLEncoding.EncodeToString(sum[:]) != challenge {
		t.Fatalf("saved pending login doesn't match the session: %+v", pending)
	}
	if left := time.Until(pending.ExpiresAt); left <= 0 || left > loginTimeout {
		t.Fatalf("pending login expires in %v, want within %v", left, loginTimeout)
	}

	s.approve(t, ctx)

	r := awaitLogin(t, ctx, done)
	if r.err != nil || r.token != "tok123" {
		t.Fatalf("expected token tok123, got %q, %v", r.token, r.err)
	}
	if strings.Contains(out.String(), "paste code here") {
		t.Fatalf("prompted for a paste without a terminal: %q", out.String())
	}
	// The URL gets a line of its own, so an agent relaying it, or a terminal
	// linking it, picks it out whole.
	if !slices.ContainsFunc(strings.Split(errOut.String(), "\n"), func(line string) bool {
		return strings.TrimSpace(line) == "https://fly.example/app/auth/cli/sess1"
	}) {
		t.Fatalf("login URL not on a line of its own; stdout %q, stderr %q", out.String(), errOut.String())
	}
	if _, err := os.Stat(pendingPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pending login left behind after a successful login: %v", err)
	}
}

// noLoopback takes the loopback callback away, as a sandbox that forbids
// listening does.
func noLoopback(t *testing.T) {
	t.Helper()

	old := listenLoopback
	listenLoopback = func() (net.Listener, error) { return nil, errors.New("listening is not allowed here") }
	t.Cleanup(func() { listenLoopback = old })
}

func TestRunWebLoginHeadlessWithoutLoopback(t *testing.T) {
	ctx, out, errOut := headlessContext(t)
	noLoopback(t)
	pendingPath := filepath.Join(state.ConfigDirectory(ctx), "pending-login.json")
	s := newLoginServer(t)

	// Nothing can deliver the code to this run, so it stops at once instead
	// of waiting out the timeout, and says the login isn't finished.
	token, err := RunWebLogin(ctx, false)
	require.ErrorContains(t, err, "the login isn't finished")
	require.ErrorContains(t, err, "fly auth login --code")
	require.Empty(t, token)

	s.mu.Lock()
	_, asked := s.args["redirect_port"]
	s.mu.Unlock()
	require.False(t, asked, "asked the browser to call back on a port nobody listens on")

	require.Contains(t, strings.Split(errOut.String(), "\n"), "    https://fly.example/app/auth/cli/sess1")
	require.Contains(t, errOut.String(), "fly auth login --code <code shown after approving>")
	require.Contains(t, errOut.String(), "Don't run `fly auth login` again")
	require.NotContains(t, out.String(), "paste code here")

	// The saved login is what `fly auth login --code` finishes.
	pending, err := loadPendingLogin(pendingPath)
	require.NoError(t, err)
	require.Equal(t, "sess1", pending.ID)

	token, finish, err := RedeemPendingLogin(ctx, "the-code")
	require.NoError(t, err)
	require.Equal(t, "tok123", token)
	finish()
	_, err = os.Stat(pendingPath)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestRunWebSignupHeadlessWithoutLoopback(t *testing.T) {
	ctx, _, errOut := headlessContext(t)
	noLoopback(t)
	pendingPath := filepath.Join(state.ConfigDirectory(ctx), "pending-login.json")
	newLoginServer(t)

	// Signup keeps failing at once, before starting anything.
	_, err := RunWebLogin(ctx, true)
	require.ErrorContains(t, err, "fly auth signup needs either an interactive terminal or a free loopback port")
	require.NotContains(t, errOut.String(), "https://fly.example/")
	require.NoFileExists(t, pendingPath)
}

func TestRunWebLoginHeadlessWithoutLoopbackOrPendingLogin(t *testing.T) {
	ctx, _, errOut := headlessContext(t)
	noLoopback(t)
	ctx = state.WithConfigDirectory(ctx, filepath.Join(t.TempDir(), "missing"))
	newLoginServer(t)

	// With nothing saved, --code can't finish it either: no URL to approve.
	_, err := RunWebLogin(ctx, false)
	require.ErrorContains(t, err, "can't save this login for `fly auth login --code`")
	require.ErrorContains(t, err, "needs either an interactive terminal or a free loopback port")
	require.NotContains(t, errOut.String(), "https://fly.example/")
}

func TestRunWebLoginCannotSavePendingLogin(t *testing.T) {
	ctx, _, errOut := headlessContext(t)
	ctx = state.WithConfigDirectory(ctx, filepath.Join(t.TempDir(), "missing"))
	s := newLoginServer(t)

	old := pendingCheckInterval
	pendingCheckInterval = 10 * time.Millisecond
	t.Cleanup(func() { pendingCheckInterval = old })

	done := make(chan waitResult, 1)
	go func() {
		token, err := RunWebLogin(ctx, false)
		done <- waitResult{token, err}
	}()

	// Leave time for many checks: with nothing saved, a missing file must not
	// read as a login finished or dropped elsewhere.
	s.waitCreated(t, ctx)
	time.Sleep(100 * time.Millisecond)
	s.approve(t, ctx)

	r := awaitLogin(t, ctx, done)
	if r.err != nil || r.token != "tok123" {
		t.Fatalf("expected the login to finish anyway, got %q, %v", r.token, r.err)
	}
	if !strings.Contains(errOut.String(), "won't be able to finish") {
		t.Fatalf("no warning that --code can't finish this login: %q", errOut.String())
	}
}

func TestRunWebLoginHeadlessOnCI(t *testing.T) {
	ctx, _, _ := headlessContext(t)
	t.Setenv("CI", "true")

	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.NotFound(w, r)
	}))
	defer ts.Close()
	fly.SetBaseURL(ts.URL)

	_, err := RunWebLogin(ctx, false)

	if err == nil || !strings.Contains(err.Error(), "FLY_API_TOKEN") {
		t.Fatalf("expected an error pointing at FLY_API_TOKEN, got %v", err)
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("started a login on CI, where nobody can approve it (%d requests)", n)
	}
}

func TestRunWebLoginHeadlessLegacyServer(t *testing.T) {
	ctx, _, _ := headlessContext(t)

	var polls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/cli_sessions":
			// A server that predates PKCE leaves "pkce" out.
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id":"sess1","auth_url":"https://fly.example/app/auth/cli/sess1"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/cli_sessions/sess1":
			polls.Add(1)
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	fly.SetBaseURL(ts.URL)

	_, err := RunWebLogin(ctx, false)

	if err == nil || !strings.Contains(err.Error(), "FLY_API_TOKEN") {
		t.Fatalf("expected an error pointing at FLY_API_TOKEN, got %v", err)
	}
	if n := polls.Load(); n != 0 {
		t.Fatalf("polled a pre-PKCE session for its token without a terminal (%d polls)", n)
	}
}

func TestRunWebLoginKeepsPendingLoginWhenStopped(t *testing.T) {
	ctx, _, _ := headlessContext(t)
	pendingPath := filepath.Join(state.ConfigDirectory(ctx), "pending-login.json")
	newLoginServer(t)

	// The caller's own deadline stops the login long before its 15 minutes
	// are up, while the session is still waiting for approval.
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()

	if _, err := RunWebLogin(ctx, false); err == nil {
		t.Fatal("expected the login to stop at the caller's deadline")
	}

	if _, err := loadPendingLogin(pendingPath); err != nil {
		t.Fatalf("a login stopped early lost its pending login, so --code can't finish it: %v", err)
	}
}

// spritesTokenAPI is a fake Sprites token endpoint that records revocations.
func spritesTokenAPI(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()

	var (
		mu      sync.Mutex
		revoked []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		mu.Lock()
		revoked = append(revoked, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization")+" "+string(body))
		mu.Unlock()

		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	return srv, &revoked
}

func TestPersistAccessTokenRevokesSavedSpritesTokens(t *testing.T) {
	ctx, _, errOut := headlessContext(t)
	dir := state.ConfigDirectory(ctx)
	t.Setenv("FLY_CONFIG_DIR", dir)
	api, revoked := spritesTokenAPI(t)

	// Tokens minted by whoever was logged in before, who is still saved.
	require.NoError(t, config.SetAccessToken(state.ConfigFile(ctx), "fm2_old-login"))
	require.NoError(t, config.SetMetricsToken(state.ConfigFile(ctx), "old-metrics"))
	require.NoError(t, spritestate.Save(dir, &spritestate.State{
		DefaultOrg: "their-org",
		Tokens:     map[string]string{spritestate.TokenKey(api.URL, "their-org"): "theirs"},
	}))

	require.NoError(t, persistAccessToken(ctx, "new-login-token"))

	// The old login revokes them; the new login, maybe someone else, must
	// not inherit them.
	require.Equal(t, []string{`DELETE /v1/organizations/their-org/tokens FlyV1 fm2_old-login {"token":"theirs"}`}, *revoked)
	require.NoFileExists(t, spritestate.Path(dir))
	require.Empty(t, errOut.String())

	saved, err := config.ReadAccessToken(state.ConfigFile(ctx))
	require.NoError(t, err)
	require.Equal(t, "new-login-token", saved)

	// The rest of the previous login is cleared, after it was used to revoke.
	file, err := os.ReadFile(state.ConfigFile(ctx))
	require.NoError(t, err)
	require.NotContains(t, string(file), "old-metrics")
}

func TestPersistAccessTokenKeepsDefaultOrgForTheNextCheck(t *testing.T) {
	ctx, _, _ := headlessContext(t)
	dir := state.ConfigDirectory(ctx)
	t.Setenv("FLY_CONFIG_DIR", dir)
	api, _ := spritesTokenAPI(t)
	require.NoError(t, config.SetAccessToken(state.ConfigFile(ctx), "fm2_old-login"))
	require.NoError(t, spritestate.Save(dir, &spritestate.State{
		DefaultOrg:     "acme",
		DefaultOrgUser: "user-1",
		Tokens:         map[string]string{spritestate.TokenKey(api.URL, "acme"): "old"},
	}))

	require.NoError(t, persistAccessToken(ctx, "new-login-token"))

	// The tokens go; the default waits for SaveToken to learn who logged in.
	st, err := spritestate.Load(dir)
	require.NoError(t, err)
	require.Equal(t, &spritestate.State{DefaultOrg: "acme", DefaultOrgUser: "user-1"}, st)
}

func TestPersistAccessTokenWithoutPreviousLoginForgetsSpritesTokens(t *testing.T) {
	ctx, _, errOut := headlessContext(t)
	dir := state.ConfigDirectory(ctx)
	t.Setenv("FLY_CONFIG_DIR", dir)

	require.NoError(t, spritestate.Save(dir, &spritestate.State{
		Tokens: map[string]string{spritestate.TokenKey("https://sprites.invalid", "their-org"): "theirs"},
	}))

	require.NoError(t, persistAccessToken(ctx, "new-login-token"))

	require.NoFileExists(t, spritestate.Path(dir))
	require.Contains(t, errOut.String(), "Sprites API tokens for their-org could not be revoked")
}

func TestPersistAccessTokenSurvivesSpritesStateErrors(t *testing.T) {
	ctx, _, errOut := headlessContext(t)
	dir := state.ConfigDirectory(ctx)
	t.Setenv("FLY_CONFIG_DIR", dir)

	// Neither the mint lock nor the state file can be used: the lock is a
	// link to somewhere that cannot be created, and a directory sits where
	// the state file goes.
	if err := os.Symlink(filepath.Join(dir, "missing", "lock"), spritestate.Path(dir)+".mint.lock"); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
	require.NoError(t, os.MkdirAll(filepath.Join(spritestate.Path(dir), "x"), 0o755))

	require.NoError(t, persistAccessToken(ctx, "new-login-token"))

	saved, err := config.ReadAccessToken(state.ConfigFile(ctx))
	require.NoError(t, err)
	require.Equal(t, "new-login-token", saved)
	require.Contains(t, errOut.String(), "Going ahead without waiting")
	require.Contains(t, errOut.String(), "saved Sprites tokens")
}

func TestPersistAccessTokenWaitsForSpritesMint(t *testing.T) {
	ctx, _, _ := headlessContext(t)
	dir := state.ConfigDirectory(ctx)
	t.Setenv("FLY_CONFIG_DIR", dir)
	api, revoked := spritesTokenAPI(t)
	require.NoError(t, config.SetAccessToken(state.ConfigFile(ctx), "fm2_old-login"))

	// An old command is still waiting for its minted token. Login must wait
	// until that token has been saved before clearing the previous state.
	unlock, err := spritestate.LockMint(ctx, dir)
	require.NoError(t, err)
	defer unlock()
	done := make(chan error, 1)
	go func() { done <- persistAccessToken(ctx, "new-login") }()
	select {
	case err := <-done:
		t.Fatalf("login did not wait for the in-flight mint: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	require.NoError(t, spritestate.Save(dir, &spritestate.State{
		Tokens: map[string]string{spritestate.TokenKey(api.URL, "acme"): "old-login-sprite-token"},
	}))
	unlock()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("login did not finish after the mint released its lock")
	}

	require.Len(t, *revoked, 1)
	require.NoFileExists(t, spritestate.Path(dir))
	saved, err := config.ReadAccessToken(state.ConfigFile(ctx))
	require.NoError(t, err)
	require.Equal(t, "new-login", saved)
}
