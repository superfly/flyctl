package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/command/root"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/iostreams"
)

func TestRemovedMCPServer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	original := []byte(`{"mcpServers":{"other":{"command":"other"}}}`)
	require.NoError(t, os.WriteFile(path, original, 0o600))

	for _, args := range [][]string{
		{},
		{"--read-only"},
		{"--allow-write", "--access-token", "test-token"},
		{"--stream", "--port", "8080"},
		{"--sse", "--inspector"},
		{"--config", path, "--server", "custom"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			code, stdout, stderr := runCLI(t, []string{"FLY_CONFIG_DIR=" + t.TempDir()}, append([]string{"mcp", "server"}, args...)...)
			require.Equal(t, 1, code)
			require.Empty(t, stdout)
			require.Contains(t, stderr, "fly mcp server has been removed")
			require.Contains(t, stderr, "fly mcp migrate")
			require.Contains(t, stderr, "https://mcp.fly.io")
			require.NotContains(t, stderr, "test-token")

			got, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, original, got)
		})
	}

	for _, help := range []string{"--help", "-h"} {
		code, stdout, _ := runCLI(t, []string{"FLY_CONFIG_DIR=" + t.TempDir()}, "mcp", "server", help)
		require.Zero(t, code)
		require.Contains(t, stdout, "fly mcp migrate")
	}
}

func TestLaunchDBArgument(t *testing.T) {
	for _, tc := range []struct{ args, db, extra string }{
		{"launch --db mpg", "mpg", ""},
		{"launch --db upg", "upg", ""},
		{"launch --db legacy", "legacy", ""},
		{"--verbose launch --name my-app --db managed -y", "managed", ""},
		{"launch --db=mpg --db unmanaged", "unmanaged", ""},
		{"launch --db mpg --db upg", "upg", ""},
		{"launch --db mpg --db=false", "false", ""},
		{"launch --db --name mpg", "true", ""},
		{"launch --db", "true", ""},
		{"launch --db=mpg", "mpg", ""},
		{"launch --db=upg", "upg", ""},
		{"launch --db=true upg", "true", "upg"},
		{"launch --db bogus", "true", "bogus"},
		{"launch --db false", "true", "false"},
		{"launch mpg --db", "true", "mpg"},
		{"launch --db --name example mpg", "true", "mpg"},
		{"launch --name --db mpg", "", "mpg"},
		{"launch --db --ha false", "true", "false"},
		{"launch -o --db upg", "", "upg"},
	} {
		t.Run(tc.args, func(t *testing.T) {
			rootCmd := root.New()
			args := normalizeLaunchDB(rootCmd, strings.Fields(tc.args))
			cmd, rest, err := rootCmd.Find(args)
			require.NoError(t, err)
			require.Equal(t, "launch", cmd.Name())
			require.NoError(t, cmd.ParseFlags(rest))
			require.Equal(t, tc.db, cmd.Flags().Lookup("db").Value.String())
			err = cmd.ValidateArgs(cmd.Flags().Args())
			if tc.extra == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, `unknown command "`+tc.extra+`"`)
			}
		})
	}
}

func TestLaunchDBExtraArgument(t *testing.T) {
	t.Setenv("FLY_CONFIG_DIR", t.TempDir())
	ios, _, _, stderr := iostreams.Test()
	code := Run(t.Context(), ios, "launch", "--db", "mpg", "extra")
	require.Equal(t, 1, code)
	require.Contains(t, stderr.String(), `unknown command "extra"`)
}

func TestLaunchDBLeavesOtherCommandsAndScannerArgsAlone(t *testing.T) {
	cmd := root.New()
	for _, line := range []string{
		"--db mpg launch",
		"launch -- --db mpg",
		"launch plan propose --db mpg",
		"ssh console --command --db mpg",
	} {
		require.Equal(t, strings.Fields(line), normalizeLaunchDB(cmd, strings.Fields(line)))
	}
}

func TestFlyNoPrompt(t *testing.T) {
	clearAgentMarkers(t)

	for val, interactive := range map[string]bool{"": true, "1": false} {
		t.Setenv("FLY_NO_PROMPT", val)

		ios, _, _, _ := iostreams.Test()
		ios.SetStdinTTY(true)
		ios.SetStdoutTTY(true)
		setNeverPromptFromEnv(ios)

		assert.Equal(t, interactive, ios.IsInteractive(), "FLY_NO_PROMPT=%q", val)
	}
}

func TestWrapParagraphs(t *testing.T) {
	in := "First paragraph that is long enough to need wrapping at twenty.\n\n" +
		"Second\nparagraph joins.\n\n" +
		"Steps:\n- one\n- two is a long item that wraps\n  - nested item that also wraps\n\n" +
		"    fly deploy --remote-only --ha=false\n"

	want := "First paragraph that\nis long enough to\nneed wrapping at\ntwenty.\n\n" +
		"Second paragraph\njoins.\n\n" +
		"Steps:\n- one\n- two is a long item\n  that wraps\n  - nested item that\n    also wraps\n\n" +
		"    fly deploy --remote-only --ha=false"

	if got := wrapParagraphs(in, 20); got != want {
		t.Errorf("got:\n%s\n\nwant:\n%s", got, want)
	}
}

func TestUnknownGroupSubcommand(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	t.Setenv("FLY_CONFIG_DIR", t.TempDir())
	ios, _, stdout, stderr := iostreams.Test()
	code := Run(context.Background(), ios, "mpg", "lst")
	assert.Equal(t, 1, code)
	assert.Empty(t, stdout.String())
	assert.Equal(t, strings.ReplaceAll("Error: unknown command \"lst\" for \"fly mpg\"\n\nDid you mean this?\n\tlist\n\nRun 'fly mpg --help' for usage.\n\n", "fly", filepath.Base(executable)), stderr.String())
}

func TestWrapKeepsCodeSpansWhole(t *testing.T) {
	in := "Log in with `fly auth login` or create an account with `fly auth signup` today."
	for width := 20; width <= 80; width++ {
		out := wrapKeepingCode(in, width)
		for _, line := range strings.Split(out, "\n") {
			require.Equal(t, 0, strings.Count(line, "`")%2, "width %d split a code span: %q", width, out)
		}
		require.Equal(t, in, strings.Join(strings.Fields(out), " "), "width %d changed the text", width)
	}
}

func TestWrapUnmatchedBacktickStillWraps(t *testing.T) {
	in := "Run `fly deploy to ship, then check the logs with fly logs and watch the dashboard for errors."
	out := wrapKeepingCode(in, 30)
	for _, line := range strings.Split(out, "\n") {
		require.LessOrEqual(t, len(line), 30, "line too long: %q", out)
	}
	require.Equal(t, in, strings.Join(strings.Fields(out), " "))
}

// spritesExecAPI is the least of the Sprites API that `fly sprites exec`
// needs: a WebSocket that reports the given output and exit status.
func spritesExecAPI(t *testing.T, stdout string, status byte) *httptest.Server {
	t.Helper()

	upgrader := websocket.Upgrader{}

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sprite-token" || !websocket.IsWebSocketUpgrade(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close() //nolint:errcheck

		_ = conn.WriteMessage(websocket.BinaryMessage, append([]byte{1}, stdout...))
		_ = conn.WriteMessage(websocket.BinaryMessage, []byte{3, status})
		_ = conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))

		// Hold the connection until the client has read the exit.
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(api.Close)

	return api
}

// runCLI runs flyctl with args in a child process and returns its exit
// status and output. Run records process-wide metrics, so it can only run one
// command per process.
func runCLI(t *testing.T, env []string, args ...string) (code int, stdout, stderr string) {
	t.Helper()

	cmd := exec.Command(os.Args[0], "-test.run=^TestCLIChild$")
	encoded, err := json.Marshal(args)
	require.NoError(t, err)

	cmd.Env = append(os.Environ(), "FLY_CLI_TEST_CHILD="+string(encoded))
	cmd.Env = append(cmd.Env, env...)

	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut

	err = cmd.Run()

	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		t.Fatalf("failed to run the child process: %v", err)
	}

	return cmd.ProcessState.ExitCode(), out.String(), errOut.String()
}

// TestCLIChild is the child process of runCLI, not a test of its own.
func TestCLIChild(t *testing.T) {
	args, ok := os.LookupEnv("FLY_CLI_TEST_CHILD")
	if !ok {
		t.Skip("only runs as a child of runCLI")
	}

	var argv []string
	require.NoError(t, json.Unmarshal([]byte(args), &argv))

	os.Exit(Run(context.Background(), iostreams.System(), argv...))
}

func spritesEnv(t *testing.T, apiURL, token string) []string {
	t.Helper()

	return []string{
		"FLY_CONFIG_DIR=" + t.TempDir(),
		"SPRITE_TOKEN=" + token,
		"SPRITES_API_URL=" + apiURL,
		"FLY_ACCESS_TOKEN=",
		"FLY_API_TOKEN=",
		"FLY_NO_UPDATE_CHECK=1",
	}
}

// The whole path from the command line to the process exit status: a remote
// command's status becomes flyctl's, and nothing is printed about it.
func TestSpritesExecRelaysExitStatus(t *testing.T) {
	for _, status := range []byte{0, 7} {
		api := spritesExecAPI(t, "remote output\n", status)

		code, stdout, stderr := runCLI(t, spritesEnv(t, api.URL, "sprite-token"),
			"sprites", "exec", "--sprite", "dev", "--no-stdin", "--", "sh", "-c", "exit 7")

		assert.Equal(t, int(status), code)
		assert.Equal(t, "remote output\n", stdout)
		assert.NotContains(t, stderr, "Error", "a relayed exit status is not a flyctl error")
	}
}

func TestSpritesCommandFailurePrintsError(t *testing.T) {
	api := spritesExecAPI(t, "", 0)

	// A real failure, unlike a relayed status, is reported and exits 1.
	code, _, stderr := runCLI(t, spritesEnv(t, api.URL, "wrong-token"),
		"sprites", "exec", "--sprite", "dev", "--no-stdin", "true")

	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, "Error: failed to start command")
}

// The whole path from a command on a sprite that does not exist to what is
// printed: the API's 404, with the body sprites-api sends, becomes a plain
// "not found" naming the organization, and a suggestion.
func TestSpritesExecOnMissingSprite(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Fly-Request-Id", "missing-sprite-request")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"sprite not found"}`))
	}))
	t.Cleanup(api.Close)

	code, _, stderr := runCLI(t, spritesEnv(t, api.URL, "sprite-token"),
		"sprites", "exec", "--sprite", "ghost", "--no-stdin", "true")

	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, "Error: sprite ghost not found in organization of the SPRITE_TOKEN token\n")
	assert.Contains(t, stderr, "Run 'fly sprites list' to see the sprites SPRITE_TOKEN can reach")
	assert.NotContains(t, stderr, "failed to start command")
	assert.NotContains(t, stderr, "bad handshake")
}

func TestSpritesAliasAndHelp(t *testing.T) {
	// `fly sprite` is the same group, and its help lists the commands.
	code, stdout, _ := runCLI(t, []string{"FLY_CONFIG_DIR=" + t.TempDir()}, "sprite", "--help")

	assert.Equal(t, 0, code)

	for _, name := range []string{"create", "exec", "console", "checkpoint", "proxy", "file"} {
		assert.Contains(t, stdout, "\n  "+name+" ")
	}
}

func TestUnknownRootCommandHintOnStderr(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	t.Setenv("FLY_CONFIG_DIR", t.TempDir())
	ios, _, stdout, stderr := iostreams.Test()
	code := Run(context.Background(), ios, "nosuchcommand")
	assert.Equal(t, 1, code)
	assert.Empty(t, stdout.String())
	assert.Contains(t, stderr.String(), "Run '"+filepath.Base(executable)+" --help' for usage.\n")
}

func TestNonInteractiveSuggestion(t *testing.T) {
	cmd := &cobra.Command{Use: "fly"}
	cmd.AddCommand(&cobra.Command{Use: "destroy"})
	sub, _, err := cmd.Find([]string{"destroy"})
	require.NoError(t, err)

	got := nonInteractiveSuggestion(sub, fmt.Errorf("wrapped: %w", prompt.ErrNonInteractive))
	assert.Contains(t, got, "`fly destroy --help`")
	assert.Contains(t, got, "--yes")
	for line := range strings.SplitSeq(got, "\n") {
		assert.LessOrEqual(t, len(line), 80)
	}

	assert.Empty(t, nonInteractiveSuggestion(sub, errors.New("other")))
	assert.Empty(t, nonInteractiveSuggestion(sub, flyerr.WithSuggestion(prompt.ErrNonInteractive, "pass --org")))
	assert.Empty(t, nonInteractiveSuggestion(sub, fmt.Errorf("wrapped: %w", prompt.NonInteractiveError("pass --name"))))
}
