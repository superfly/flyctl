package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/tokens"

	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/iostreams"
)

// loginTestContext builds the context runLogin expects, with --code set.
func loginTestContext(t *testing.T, dir, apiBaseURL, code string) (context.Context, *bytes.Buffer) {
	t.Helper()

	fs := pflag.NewFlagSet("login", pflag.ContinueOnError)
	fs.Bool("interactive", false, "")
	fs.Bool("force", false, "")
	for _, name := range []string{"email", "password", "otp", "code"} {
		fs.String(name, "", "")
	}
	require.NoError(t, fs.Set("code", code))

	streams, _, stdout, stderr := iostreams.Test()
	ctx := flag.NewContext(t.Context(), fs)
	ctx = config.NewContext(ctx, &config.Config{
		APIBaseURL: apiBaseURL,
		Tokens:     new(tokens.Tokens),
	})
	ctx = state.WithConfigDirectory(ctx, dir)
	ctx = state.WithHostname(ctx, "test-host")
	ctx = iostreams.NewContext(ctx, streams)
	ctx = logger.NewContext(ctx, logger.New(stderr, logger.Info, false))

	return ctx, stdout
}

func TestRunLoginWithCode(t *testing.T) {
	dir := logoutTestDir(t)
	t.Setenv("FLY_AGENT_SOCKET_PATH", "") // SaveToken stops the agent; keep it to the scratch dir

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/cli_sessions/sess1/redeem":
			var body struct {
				Code         string `json:"code"`
				CodeVerifier string `json:"code_verifier"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Code != "the-code" || body.CodeVerifier != "the-verifier" {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"error":"invalid_code"}`)
				return
			}
			fmt.Fprint(w, `{"id":"sess1","access_token":"tok123","pkce":true}`)
		case "/graphql":
			fmt.Fprint(w, `{"data":{"viewer":{"__typename":"User","id":"u1","email":"agent@example.com"}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	fly.SetBaseURL(ts.URL)

	// An earlier `fly auth login` left this session waiting for its code.
	pendingPath := filepath.Join(dir, "pending-login.json")
	require.NoError(t, os.WriteFile(pendingPath, []byte(`{"id":"sess1","verifier":"the-verifier","expires_at":"2999-01-01T00:00:00Z"}`), 0o600))

	ctx, stdout := loginTestContext(t, dir, ts.URL, "the-code")

	require.NoError(t, runLogin(ctx))

	token, err := config.ReadAccessToken(filepath.Join(dir, config.FileName))
	require.NoError(t, err)
	assert.Equal(t, "tok123", token)
	assert.Contains(t, stdout.String(), "agent@example.com")
	assert.NoFileExists(t, pendingPath)
}

func TestRunLoginByAgentWhileLoggedIn(t *testing.T) {
	const works = "fm2_works" // a macaroon the fake API accepts

	cases := []struct {
		name      string
		operator  string
		saved     string        // the saved login's token
		age       time.Duration // since the saved login; 0 means no timestamp
		terminal  bool
		force     bool
		envToken  bool
		wantLogin bool // a new browser login starts
	}{
		{name: "agent, saved login works", operator: "agent", saved: works, age: time.Hour},
		{name: "agent, saved login rejected", operator: "agent", saved: "fm2_rejected", age: time.Hour, wantLogin: true},
		{name: "agent, no saved login", operator: "agent", age: time.Hour, wantLogin: true},
		{name: "agent, legacy token", operator: "agent", saved: "works", age: time.Hour, wantLogin: true},
		{name: "agent, session past its age", operator: "agent", saved: works, age: command.TokenTimeout + time.Hour, wantLogin: true},
		{name: "agent, no login timestamp", operator: "agent", saved: works, wantLogin: true},
		{name: "agent with --force", operator: "agent", saved: works, age: time.Hour, force: true, wantLogin: true},
		{name: "agent with a token in the environment", operator: "agent", saved: works, age: time.Hour, envToken: true, wantLogin: true},
		{name: "agent-like terminal (an IDE)", operator: "agent", saved: works, age: time.Hour, terminal: true, wantLogin: true},
		{name: "person", operator: "interactive", saved: works, age: time.Hour, wantLogin: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := logoutTestDir(t)
			for _, key := range []string{"CI", "GITHUB_ACTIONS", "CONTINUOUS_INTEGRATION", "BUILD_NUMBER", "RUN_ID", config.AccessTokenEnvKey, config.APITokenEnvKey} {
				t.Setenv(key, "") // restores the original value after the test
				os.Unsetenv(key)
			}
			if tc.envToken {
				t.Setenv(config.APITokenEnvKey, "from-env")
			}
			t.Setenv("PATH", t.TempDir()) // no browser opens

			old := detectOperator
			detectOperator = func() string { return tc.operator }
			t.Cleanup(func() { detectOperator = old })

			if tc.saved != "" {
				require.NoError(t, config.SetAccessToken(filepath.Join(dir, config.FileName), tc.saved))
			}

			var sessions atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/graphql":
					if !strings.HasSuffix(r.Header.Get("Authorization"), " "+works) {
						w.WriteHeader(http.StatusUnauthorized)
						fmt.Fprint(w, `{"errors":[{"message":"unauthorized"}]}`)
						return
					}
					fmt.Fprint(w, `{"data":{"viewer":{"__typename":"User","id":"u1","email":"agent@example.com"}}}`)
				case "/api/v1/cli_sessions":
					// Seeing the login start is enough; fail it at once.
					sessions.Add(1)
					w.WriteHeader(http.StatusInternalServerError)
				default:
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()
			fly.SetBaseURL(ts.URL)

			ctx, stdout := loginTestContext(t, dir, ts.URL, "")
			if tc.age != 0 {
				config.FromContext(ctx).LastLogin = time.Now().Add(-tc.age)
			}
			iostreams.FromContext(ctx).SetStdinTTY(tc.terminal)
			if tc.force {
				require.NoError(t, flag.FromContext(ctx).Set("force", "true"))
			}

			err := runLogin(ctx)

			if tc.wantLogin {
				require.Error(t, err)
				assert.Equal(t, int32(1), sessions.Load(), "no new login started")
				assert.NotContains(t, stdout.String(), "Already logged in")

				return
			}
			require.NoError(t, err)
			assert.Zero(t, sessions.Load(), "started a login while the saved one works")
			assert.Contains(t, stdout.String(), "Already logged in as agent@example.com")
			assert.Contains(t, stdout.String(), "fly auth login --force")
		})
	}
}
