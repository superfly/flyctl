package sprites

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyerr"
)

func TestCommandTree(t *testing.T) {
	root := New()

	want := []string{
		"network-policy", "connectors",
		"api", "attach", "checkpoint", "config", "console", "create", "destroy", "exec",
		"keep-awake", "start", "stop", "suspend",
		"file", "info", "list", "proxy", "restore", "sessions", "url", "use",
		"logs", "services",
		"fork",
		"automations", "grants",
		"usage", "labels", "spend-limit", "ssh-keys",
		"fly-network",
	}

	var got []string
	for _, cmd := range root.Commands() {
		got = append(got, cmd.Name())
	}

	assert.ElementsMatch(t, want, got)
	assert.Contains(t, root.Aliases, "sprite")

	// Every command says what it does, and every leaf takes the shared flags.
	// Commands that act on an organization, like list, hide and ignore
	// --sprite.
	orgCommands := []string{
		"sprites list", "sprites labels add", "sprites labels remove",
		"sprites ssh-keys list", "sprites ssh-keys revoke",
		"sprites grants list", "sprites grants get", "sprites grants create",
		"sprites grants update", "sprites grants delete",
		"sprites fly-network show", "sprites fly-network connect", "sprites fly-network update",
		"sprites fly-network rotate-token", "sprites fly-network disconnect",
	}

	var walk func(cmd *cobra.Command)
	walk = func(cmd *cobra.Command) {
		assert.NotEmpty(t, cmd.Short, cmd.CommandPath())
		assert.NotEmpty(t, cmd.Long, cmd.CommandPath())

		if cmd.Runnable() {
			assert.NotNil(t, cmd.Flags().Lookup("org"), cmd.CommandPath())

			f := cmd.Flags().Lookup("sprite")
			require.NotNil(t, f, cmd.CommandPath())
			assert.Equal(t, slices.Contains(orgCommands, cmd.CommandPath()), f.Hidden, cmd.CommandPath())
		}

		for _, child := range cmd.Commands() {
			walk(child)
		}
	}
	walk(root)

	subcommands := func(name string) []string {
		var names []string

		for _, cmd := range root.Commands() {
			if cmd.Name() != name {
				continue
			}

			for _, child := range cmd.Commands() {
				names = append(names, child.Name())
			}
		}

		return names
	}

	assert.ElementsMatch(t, []string{"create", "list", "info", "delete", "restore"}, subcommands("checkpoint"))
	assert.ElementsMatch(t, []string{"list", "attach", "kill"}, subcommands("sessions"))
	assert.ElementsMatch(t, []string{"list", "status", "register", "unregister", "start", "stop", "restart", "logs"}, subcommands("services"))
	assert.ElementsMatch(t, []string{"edit", "push", "pull"}, subcommands("file"))
	assert.ElementsMatch(t, []string{"add", "remove"}, subcommands("labels"))
	assert.ElementsMatch(t, []string{"list", "revoke"}, subcommands("ssh-keys"))
	assert.ElementsMatch(t, []string{"update"}, subcommands("config"))
	assert.ElementsMatch(t, []string{"update"}, subcommands("url"))
	assert.ElementsMatch(t, []string{"list", "get", "create", "update", "pause", "resume", "run", "delete"}, subcommands("automations"))
	assert.ElementsMatch(t, []string{"list", "get", "create", "update", "delete"}, subcommands("grants"))
	assert.ElementsMatch(t, []string{"list", "find"}, subcommands("connectors"))
	assert.ElementsMatch(t, []string{"show", "connect", "update", "rotate-token", "disconnect"}, subcommands("fly-network"))
}

func TestRequireSessionSkipsLoginWithEnvToken(t *testing.T) {
	t.Setenv(tokenEnv, "from-env")

	// With a token in the environment there is no Fly.io session to check,
	// so the context is returned untouched rather than examined.
	ctx := flag.NewContext(context.Background(), newInfo().Flags())

	got, err := requireSession(ctx)
	require.NoError(t, err)
	assert.Equal(t, ctx, got)
}

func TestNewSessionWithEnvToken(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("dev")

	e := newEnv(t, newList())
	t.Setenv(tokenEnv, "test-token")
	t.Setenv("SPRITES_API_URL", api.URL)

	s, err := newSession(e.ctx)
	require.NoError(t, err)

	assert.Equal(t, api.URL, s.APIURL)
	assert.Equal(t, "test-token", s.Token)
	assert.Empty(t, s.Org)
	assert.False(t, s.cached)
	assert.Contains(t, s.orgDisplay(), tokenEnv)

	// The client it built reaches the API with that token.
	sprite, err := s.Client.GetSprite(e.ctx, "dev")
	require.NoError(t, err)
	assert.Equal(t, "dev", sprite.Name())
}

func TestCanonicalOrgLeavesRealSlugsAlone(t *testing.T) {
	e := newEnv(t, newList())

	org, err := canonicalOrg(e.ctx, "acme")
	require.NoError(t, err)
	assert.Equal(t, "acme", org)
}

func TestSpriteNameNotInteractive(t *testing.T) {
	api := newSpritesAPI(t)

	e := newEnv(t, newInfo())

	// Nothing names a sprite and nobody can be asked.
	_, err := api.session().spriteName(e.ctx, "")
	require.ErrorIs(t, err, errNoSprite)
	assert.Contains(t, flyerr.GetErrorSuggestion(err), "fly sprites use")

	_, err = api.session().selectSprite(e.ctx)
	require.ErrorContains(t, err, "not running interactively")
	assert.Empty(t, api.requested(), "nothing is listed when nobody can pick")

	sprite, err := api.session().sprite(e.ctx, "dev")
	require.NoError(t, err)
	assert.Equal(t, "dev", sprite.Name())
}

func TestCreate(t *testing.T) {
	api := newSpritesAPI(t)

	e := newEnv(t, newCreate(), "--label", "env:dev", "--label", "team:web", "my-sprite")
	require.NoError(t, runCreate(e.ctx, api.session()))

	out := e.out.String()
	assert.Contains(t, out, "Creating sprite my-sprite in organization acme")
	assert.Contains(t, out, "Created sprite my-sprite")
	assert.Contains(t, out, "URL: https://my-sprite.sprites.app")

	// Not a terminal, so no console is opened, and stderr says why.
	assert.NotContains(t, out, "Connecting to console")
	assert.NotContains(t, out, "Not opening a console", "stdout keeps its old form")
	assert.Nil(t, api.lastExecQuery())
	assert.Contains(t, e.errOut.String(), "Not opening a console because flyctl isn't running in a terminal")
	assert.Contains(t, e.errOut.String(), "Open one with: fly sprites console --sprite my-sprite --org acme\n")

	assert.Equal(t, []string{"env:dev", "team:web"}, api.sprites["my-sprite"].info["labels"])
}

// Ensure the SDK and direct HTTP create requests carry the command's W3C context.
func TestCreatePropagatesTraceContext(t *testing.T) {
	const traceparent = "00-12345678901234567890123456789012-1234567890123456-01"
	const tracestate = "fly=test"
	for _, tt := range []struct {
		name       string
		createArgs []string
		wantConfig bool
	}{
		{name: "SDK"},
		{name: "direct", createArgs: []string{"--max-cpus", "4"}, wantConfig: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/v1/sprites" {
					assert.Equal(t, traceparent, r.Header.Get("traceparent"))
					assert.Equal(t, tracestate, r.Header.Get("tracestate"))

					var body struct {
						Config map[string]any `json:"config"`
					}
					if assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
						assert.Equal(t, tt.wantConfig, len(body.Config) > 0)
					}
					jsonReply(w, http.StatusCreated, map[string]any{"name": "my-sprite", "backend": "compute_provider"})

					return
				}

				http.NotFound(w, r)
			}))
			defer api.Close()

			args := append([]string{"--skip-console", "my-sprite"}, tt.createArgs...)
			e := newEnv(t, newCreate(), args...)
			t.Setenv(tokenEnv, "test-token")
			t.Setenv("SPRITES_API_URL", api.URL)

			ctx := propagation.TraceContext{}.Extract(e.ctx, propagation.MapCarrier{"traceparent": traceparent, "tracestate": tracestate})
			s, err := newSession(ctx)
			require.NoError(t, err)
			defer s.close(ctx)

			require.NoError(t, runCreate(ctx, s))
		})
	}
}

func TestCreateSaysWhenAnAgentSkipsTheConsole(t *testing.T) {
	api := newSpritesAPI(t)

	e := newEnv(t, newCreate(), "my-sprite")
	t.Setenv("FLY_NO_PROMPT", "")
	e.ios.SetStdinTTY(true)
	e.ios.SetStdoutTTY(true)
	e.ios.SetNeverPrompt(true)
	e.ios.SetAgentRun("CLAUDECODE")
	require.NoError(t, runCreate(e.ctx, api.session()))

	assert.Contains(t, e.errOut.String(), "CLAUDECODE is set, which means a coding agent ran this command")
	assert.Nil(t, api.lastExecQuery())
}

func TestCreateDoesNotBlameAnAgentForAMissingTerminal(t *testing.T) {
	api := newSpritesAPI(t)

	// An agent marker with no terminal: the terminal decided, not the agent.
	e := newEnv(t, newCreate(), "my-sprite")
	e.ios.SetAgentRun("CLAUDECODE")
	require.NoError(t, runCreate(e.ctx, api.session()))

	assert.NotContains(t, e.errOut.String(), "CLAUDECODE")
	assert.Contains(t, e.errOut.String(), "isn't running in a terminal")
}

func TestCreateSkipConsoleIsQuiet(t *testing.T) {
	api := newSpritesAPI(t)

	e := newEnv(t, newCreate(), "--skip-console", "my-sprite")
	require.NoError(t, runCreate(e.ctx, api.session()))

	assert.NotContains(t, e.errOut.String(), "Not opening a console", "the person asked for no console")
}

func TestCreateTakesNameFromSpriteFlag(t *testing.T) {
	api := newSpritesAPI(t)

	e := newEnv(t, newCreate(), "--sprite", "from-flag")
	require.NoError(t, runCreate(e.ctx, api.session()))
	assert.Contains(t, api.sprites, "from-flag")
}

func TestCreateRejectsBadNames(t *testing.T) {
	api := newSpritesAPI(t)

	e := newEnv(t, newCreate(), "Bad_Name")
	require.ErrorContains(t, runCreate(e.ctx, api.session()), "lowercase letters")

	// With no name and nobody to ask, say so rather than failing obscurely.
	e = newEnv(t, newCreate())
	require.ErrorContains(t, runCreate(e.ctx, api.session()), "sprite name is required")

	assert.Empty(t, api.requested(), "nothing is created from an invalid request")
}

func TestCreateReportsAPIError(t *testing.T) {
	api := newSpritesAPI(t)

	e := newEnv(t, newCreate(), "my-sprite")
	require.ErrorContains(t, runCreate(e.ctx, sessionWithToken(api, "wrong")), "failed to create sprite")
	assert.NotContains(t, e.out.String(), "Created sprite")
}

func TestUse(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("dev")

	e := newEnv(t, newUse(), "dev")
	require.NoError(t, runUse(e.ctx, api.session()))

	sf, _, err := readSpriteFile(e.workDir)
	require.NoError(t, err)
	assert.Equal(t, &spriteFile{Organization: "acme", Sprite: "dev"}, sf)
	assert.Contains(t, e.out.String(), "Now using sprite dev from organization acme")
}

func TestUseWithEnvironmentTokenRecordsSpriteOrg(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("dev")

	// SPRITE_TOKEN leaves the session without an organization.
	s := api.session()
	s.Org = ""

	e := newEnv(t, newUse(), "dev")
	require.NoError(t, runUse(e.ctx, s))

	sf, _, err := readSpriteFile(e.workDir)
	require.NoError(t, err)
	assert.Equal(t, &spriteFile{Organization: "acme", Sprite: "dev"}, sf,
		"an empty organization would match a same-named sprite in any organization")
	assert.Contains(t, e.out.String(), "from organization acme")
}

func TestUseAndCreateRejectConflictingNames(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("foo")
	api.addSprite("bar")

	e := newEnv(t, newUse(), "foo", "--sprite", "bar")
	require.ErrorContains(t, runUse(e.ctx, api.session()), "both as an argument (foo) and with --sprite (bar)")
	assert.NoFileExists(t, filepath.Join(e.workDir, spriteFileName))

	e = newEnv(t, newCreate(), "baz", "--sprite", "qux")
	require.ErrorContains(t, runCreate(e.ctx, api.session()), "both as an argument (baz) and with --sprite (qux)")
	assert.NotContains(t, api.sprites, "baz")
	assert.NotContains(t, api.sprites, "qux")

	// The same name both ways is not a conflict.
	e = newEnv(t, newCreate(), "baz", "--sprite", "baz")
	require.NoError(t, runCreate(e.ctx, api.session()))
	assert.Contains(t, api.sprites, "baz")
}

func TestUseRejectsUnknownSprite(t *testing.T) {
	api := newSpritesAPI(t)

	e := newEnv(t, newUse(), "ghost")
	require.ErrorContains(t, runUse(e.ctx, api.session()), "failed to find sprite ghost")

	assert.NoFileExists(t, filepath.Join(e.workDir, ".sprite"), "a sprite that does not exist is not recorded")
}

func TestUseNeedsNameWhenNotInteractive(t *testing.T) {
	api := newSpritesAPI(t)

	e := newEnv(t, newUse())
	require.ErrorContains(t, runUse(e.ctx, api.session()), "sprite name is required")
}

func TestUseUnset(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	require.NoError(t, writeSpriteFile(dir, "acme", "dev"))

	// --unset works without a session: the command's own RunE handles it
	// before anything asks for a login.
	var out bytes.Buffer

	cmd := newUse()
	cmd.SetOut(&out)
	require.NoError(t, cmd.ParseFlags([]string{"--unset"}))
	require.NoError(t, cmd.RunE(cmd, nil))

	assert.NoFileExists(t, filepath.Join(dir, ".sprite"))
	assert.Contains(t, out.String(), "Removed the .sprite file")

	// A second time there is nothing to remove.
	require.ErrorContains(t, cmd.RunE(cmd, nil), "no .sprite file")
}

func TestInfo(t *testing.T) {
	api := newSpritesAPI(t)
	sp := api.addSprite("dev")
	sp.info["labels"] = []string{"env:dev"}
	sp.info["url_settings"] = map[string]any{"auth": "public"}
	sp.info["last_running_at"] = time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)

	e := newEnv(t, newInfo(), "dev")
	require.NoError(t, runInfo(e.ctx, api.session()))

	out := e.out.String()
	for _, want := range []string{
		"Name:            dev",
		"Organization:    acme",
		"ID:              sprite-dev",
		"Status:          running",
		"Created:         2026-01-02T03:04:05Z",
		"Last running:    2026-02-03T04:05:06Z",
		"URL:             https://dev.sprites.app",
		"Auth:            public",
		"Labels:          env:dev",
	} {
		assert.Contains(t, out, want)
	}
}

func TestInfoJSON(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("dev").info["labels"] = []string{"env:dev"}

	e := newEnv(t, newInfo(), "--json", "dev")
	require.NoError(t, runInfo(e.ctx, api.session()))

	var got spriteJSON
	require.NoError(t, json.Unmarshal(e.out.Bytes(), &got))
	assert.Equal(t, "dev", got.Name)
	assert.Equal(t, []string{"env:dev"}, got.Labels)
	assert.Equal(t, "https://dev.sprites.app", got.URL)
}

func TestInfoWithoutURL(t *testing.T) {
	api := newSpritesAPI(t)
	delete(api.addSprite("dev").info, "url")

	e := newEnv(t, newInfo(), "dev")
	require.NoError(t, runInfo(e.ctx, api.session()))
	assert.Contains(t, e.out.String(), "No URL available for sprite dev")
}

func TestInfoUnknownSprite(t *testing.T) {
	api := newSpritesAPI(t)

	e := newEnv(t, newInfo(), "ghost")
	require.ErrorContains(t, runInfo(e.ctx, api.session()), "failed to get sprite info")
}

func TestConfigShow(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("dev")

	// Defaults when the API reports no settings.
	e := newEnv(t, newConfig(), "dev")
	require.NoError(t, runConfigShow(e.ctx, api.session()))
	assert.Equal(t, "url-auth:          sprite\nprivate-access:    admins\nlabels:            (none)\nrequired-labels:   (none)\n", e.out.String())

	api.sprites["dev"].info["url_settings"] = map[string]any{"auth": "sprite", "private_access": "org_users"}
	api.sprites["dev"].info["labels"] = []string{"a", "b"}

	e = newEnv(t, newConfig(), "dev")
	require.NoError(t, runConfigShow(e.ctx, api.session()))
	assert.Equal(t, "url-auth:          sprite\nprivate-access:    org_users\nlabels:            a, b\nrequired-labels:   (none)\n", e.out.String())
}

func TestURL(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("dev")

	e := newEnv(t, newURL(), "dev")
	require.NoError(t, runURL(e.ctx, api.session()))
	assert.Equal(t, "URL: https://dev.sprites.app\nAuth: sprite\n", e.out.String())
	assert.Contains(t, e.errOut.String(), "Private: only signed-in org admins can open it.")
	// The org may have come from --org or FLY_ORG, so the commands name it.
	assert.Contains(t, e.errOut.String(), "fly sprites config update dev --org acme --url-auth public")

	// A token from the environment decides the org, so there is none to name.
	e = newEnv(t, newURL(), "dev")
	require.NoError(t, runURL(e.ctx, tokenSession(api)))
	assert.Contains(t, e.errOut.String(), "fly sprites config update dev --url-auth public")
	assert.NotContains(t, e.errOut.String(), "--org")

	api.sprites["dev"].info["url_settings"] = map[string]any{"auth": "sprite", "private_access": "org_users"}

	e = newEnv(t, newURL(), "dev")
	require.NoError(t, runURL(e.ctx, api.session()))
	assert.Contains(t, e.errOut.String(), "Private: only signed-in org members can open it.")
	assert.Contains(t, e.errOut.String(), "--url-auth public")

	// A setting this flyctl doesn't know is shown as is, not as admins.
	api.sprites["dev"].info["url_settings"] = map[string]any{"auth": "sprite", "private_access": "something_new"}

	e = newEnv(t, newURL(), "dev")
	require.NoError(t, runURL(e.ctx, api.session()))
	assert.Contains(t, e.errOut.String(), "Private (private-access: something_new).")
	assert.NotContains(t, e.errOut.String(), "admins")

	api.sprites["dev"].info["url_settings"] = map[string]any{"auth": "public"}

	e = newEnv(t, newURL(), "dev")
	require.NoError(t, runURL(e.ctx, api.session()))
	assert.Equal(t, "URL: https://dev.sprites.app\nAuth: public\n", e.out.String())
	assert.Empty(t, e.errOut.String())

	api.sprites["dev"].info["url_settings"] = map[string]any{"auth": "sprite"}

	e = newEnv(t, newURL(), "--json", "dev")
	require.NoError(t, runURL(e.ctx, api.session()))
	assert.Empty(t, e.errOut.String())

	delete(api.sprites["dev"].info, "url")

	e = newEnv(t, newURL(), "dev")
	require.NoError(t, runURL(e.ctx, api.session()))
	assert.Equal(t, "No URL available for sprite dev\n", e.out.String())
}

func TestURLUpdate(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("dev")

	// "default" is the old name for "sprite".
	e := newEnv(t, newURLUpdate(), "--sprite", "dev", "--auth", "default")
	require.NoError(t, runURLUpdate(e.ctx, api.session()))

	assert.Equal(t, map[string]any{"auth": "sprite"}, api.sprites["dev"].info["url_settings"])
	assert.Contains(t, e.out.String(), "Auth: sprite")
	assert.Contains(t, e.out.String(), "URL: https://dev.sprites.app")

	for args, want := range map[string]string{"": "--auth is required", "nope": `invalid --auth "nope"`} {
		flags := []string{"--sprite", "dev"}
		if args != "" {
			flags = append(flags, "--auth", args)
		}

		e := newEnv(t, newURLUpdate(), flags...)
		require.ErrorContains(t, runURLUpdate(e.ctx, api.session()), want)
	}
}

func TestListInTerminal(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("alpha").info["url_settings"] = map[string]any{"auth": "public"}

	beta := api.addSprite("beta")
	beta.info["status"] = "cold"
	beta.info["last_running_at"] = time.Now().Add(-2 * time.Hour)

	e := newEnv(t, newList())
	e.ios.SetStdoutTTY(true)

	require.NoError(t, runList(e.ctx, api.session()))

	out := e.out.String()
	assert.Contains(t, out, "acme: 2 / 10 running, 0 / 10 warm")
	assert.Contains(t, out, "alpha.sprites.app (public)")
	assert.Contains(t, out, "2h ago")
	assert.Regexp(t, `(?i)name.*status.*url.*created.*last running`, out)
}

func TestListEmpty(t *testing.T) {
	api := newSpritesAPI(t)

	e := newEnv(t, newList())
	e.ios.SetStdoutTTY(true)
	require.NoError(t, runList(e.ctx, api.session()))
	assert.Equal(t, "No sprites found in organization acme\n", e.out.String())

	e = newEnv(t, newList(), "--prefix", "zz")
	e.ios.SetStdoutTTY(true)
	require.NoError(t, runList(e.ctx, api.session()))
	assert.Equal(t, "No sprites found with prefix 'zz' in organization acme\n", e.out.String())
}

func TestListSummaryWithoutOrgTotals(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("a")
	api.addSprite("b").info["status"] = "warm"
	api.addSprite("c").info["status"] = "cold"

	result, err := api.session().Client.ListAllSpritesResult(context.Background(), "", nil)
	require.NoError(t, err)

	// Older API responses carry no totals, so they are counted here.
	result.Org = nil
	assert.Equal(t, "acme: 1 / 3 running, 1 / 3 warm (3 total)", listSummary(api.session(), result))
}

func TestListWatchStopsWhenCancelled(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("alpha")

	e := newEnv(t, newList(), "--watch")
	e.ios.SetStdinTTY(true)
	e.ios.SetStdoutTTY(true)

	ctx, cancel := context.WithCancel(e.ctx)

	done := make(chan error, 1)
	go func() { done <- runList(ctx, api.session()) }()

	// Wait for the first draw, then stop as Ctrl+C would.
	require.Eventually(t, func() bool { return len(api.requested()) > 1 }, 5*time.Second, 10*time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("watch did not stop when cancelled")
	}

	assert.Contains(t, e.out.String(), "alpha")
	assert.Contains(t, e.out.String(), "Press Ctrl+C to stop")
}

// Ensure a missing target records strict delete intent without exporting the Sprite name.
func TestDestroyUnknownSprite(t *testing.T) {
	api := newSpritesAPI(t)

	e := newEnv(t, newDestroy(), "--force", "ghost")
	recording := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recording))
	ctx, span := tp.Tracer("test").Start(e.ctx, "cmd.sprites.destroy")
	require.ErrorContains(t, runDestroy(ctx, api.session()), "failed to destroy sprite")
	span.End()
	attrs := recording.Ended()[0].Attributes()
	assert.Contains(t, attrs, attribute.String("sprites.delete.intent", "explicit"))
	assert.Contains(t, attrs, attribute.Bool("sprites.delete.accept_absent", false))
	assert.NotContains(t, fmt.Sprint(attrs), "ghost")
}

func TestDestroyKeepsParentDirectorySpriteFile(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("dev")

	e := newEnv(t, newDestroy(), "--yes")

	// The .sprite file is in a parent of the working directory. It names the
	// sprite to destroy, but it is not this directory's to remove.
	parent := e.workDir
	child := filepath.Join(parent, "sub")
	require.NoError(t, os.Mkdir(child, 0o755))
	require.NoError(t, writeSpriteFile(parent, "acme", "dev"))

	e.ctx = withWorkDir(e.ctx, child)

	require.NoError(t, runDestroy(e.ctx, api.session()))
	assert.NotContains(t, api.sprites, "dev")
	assert.FileExists(t, filepath.Join(parent, ".sprite"))
}

// tokenSession is a session as SPRITE_TOKEN makes it: the token decides the
// organization, so the session doesn't know it.
func tokenSession(api *spritesAPI) *session {
	s := api.session()
	s.Org = ""

	return s
}

func TestSpriteFileOrgCheckedAgainstEnvToken(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("dev").info["organization"] = "personal"

	// The file names acme/dev; the token reaches personal/dev.
	e := newEnv(t, newDestroy(), "--yes")
	require.NoError(t, writeSpriteFile(e.workDir, "acme", "dev"))

	err := runDestroy(e.ctx, tokenSession(api))
	require.ErrorContains(t, err, "names sprite dev in organization acme, but SPRITE_TOKEN is for organization personal")
	assert.Contains(t, flyerr.GetErrorSuggestion(err), "pass --sprite")
	assert.Contains(t, api.sprites, "dev", "the other organization's sprite is not destroyed")
}

func TestSpriteFileOrgMatchesEnvToken(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("dev")

	e := newEnv(t, newInfo())
	require.NoError(t, writeSpriteFile(e.workDir, "acme", "dev"))

	name, err := tokenSession(api).namedSprite(e.ctx, "")
	require.NoError(t, err)
	assert.Equal(t, "dev", name)
}

func TestSpriteFileSpriteUnreachableWithEnvToken(t *testing.T) {
	api := newSpritesAPI(t)

	e := newEnv(t, newInfo())
	require.NoError(t, writeSpriteFile(e.workDir, "acme", "dev"))

	_, err := tokenSession(api).namedSprite(e.ctx, "")
	require.ErrorContains(t, err, "which SPRITE_TOKEN cannot reach")
}

func TestSpriteFlagSkipsOrgCheckWithEnvToken(t *testing.T) {
	api := newSpritesAPI(t)

	// --sprite names the sprite outright, so the file isn't consulted.
	e := newEnv(t, newInfo(), "--sprite", "other")
	require.NoError(t, writeSpriteFile(e.workDir, "acme", "dev"))

	name, err := tokenSession(api).namedSprite(e.ctx, "")
	require.NoError(t, err)
	assert.Equal(t, "other", name)
	assert.Empty(t, api.requested())
}

// The SDK's list drops each sprite's labels, so --json read them as missing.
func TestListJSONKeepsLabels(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("alpha").info["labels"] = []string{"env:prod", "team:web"}
	api.addSprite("beta")

	e := newEnv(t, newList(), "--json")
	require.NoError(t, runList(e.ctx, api.session()))

	var out struct {
		Sprites []struct {
			Name   string   `json:"name"`
			Labels []string `json:"labels"`
		} `json:"sprites"`
	}
	require.NoError(t, json.Unmarshal(e.out.Bytes(), &out))
	require.Len(t, out.Sprites, 2)
	assert.Equal(t, []string{"env:prod", "team:web"}, out.Sprites[0].Labels)
	assert.Nil(t, out.Sprites[1].Labels)
}

// The listing follows continuation tokens, as the SDK's did.
func TestListFollowsPages(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("continuation_token") == "" {
			writeJSONResponse(w, map[string]any{
				"sprites":                 []map[string]any{{"name": "alpha", "status": "running", "labels": []string{"a"}}},
				"org":                     map[string]any{"name": "acme", "running": 1, "running_limit": 10},
				"has_more":                true,
				"next_continuation_token": "page2",
			})

			return
		}

		writeJSONResponse(w, map[string]any{
			"sprites": []map[string]any{{"name": "beta", "status": "cold", "labels": []string{"b"}}},
			"org":     map[string]any{"name": "ignored"},
		})
	})

	e := newEnv(t, newList(), "--json", "--prefix", "a b")
	require.NoError(t, runList(e.ctx, testSession(api)))

	assert.Equal(t, []string{
		"GET /v1/sprites?max_results=100&prefix=a+b",
		"GET /v1/sprites?continuation_token=page2&max_results=100&prefix=a+b",
	}, api.requests)

	var out listJSON
	require.NoError(t, json.Unmarshal(e.out.Bytes(), &out))
	require.Len(t, out.Sprites, 2)
	assert.Equal(t, []string{"a"}, out.Sprites[0].Labels)
	assert.Equal(t, []string{"b"}, out.Sprites[1].Labels)
	assert.Equal(t, "acme", out.Org.Name, "the first page's totals")
}
