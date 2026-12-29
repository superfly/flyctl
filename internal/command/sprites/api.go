package sprites

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/iostreams"
)

func newAPI() *cobra.Command {
	const (
		short = "Make an authenticated Sprites API request with curl"

		long = `Call the Sprites API with curl, adding the API address and your token.

Paths starting with /v1/ are used as given. Other paths are resolved against
the target sprite when there is one, so /checkpoints becomes
/v1/sprites/<sprite>/checkpoints, and against /v1 otherwise.

Everything after the path is passed to curl. When the output is piped, curl
runs with -sS, so it prints errors but no progress meter or warnings; pass
--no-silent to get them back.

An HTTP error status (400 or more) exits with status 22, as curl's --fail
does, but the response body is still printed. Passing your own -D
(--dump-header) turns that off, since the command reads the status from it.
`
	)

	cmd := newCommand("api [flags] <path> [curl options]", short, long, runAPI)
	setSpriteArgs(cmd, spriteArgsOptional)
	cmd.Args = cobra.MinimumNArgs(1)
	cmd.Example = `  fly sprites api /v1/sprites
  fly sprites api -s my-sprite /checkpoints
  fly sprites api /v1/sprites -X POST -d '{"name":"my-sprite"}'`

	// Stop parsing flags at the path so curl's options reach curl.
	cmd.Flags().SetInterspersed(false)

	return streaming(cmd)
}

func runAPI(ctx context.Context, s *session) error {
	ios := iostreams.FromContext(ctx)

	args := flag.Args(ctx)
	path, curlArgs := args[0], args[1:]

	// The standalone CLI separated curl's options with "--".
	if len(curlArgs) > 0 && curlArgs[0] == "--" {
		curlArgs = curlArgs[1:]
	}

	// The sprite is optional here: organization-level paths have none.
	sprite, err := s.namedSprite(ctx, "")
	if err != nil && !errors.Is(err, errNoSprite) {
		return err
	}

	url := s.APIURL + apiPath(path, sprite)

	curl, err := exec.LookPath("curl")
	if err != nil {
		return flyerr.WithSuggestion(errors.New("curl is not installed"), "Install curl to use this command.")
	}

	// Hand curl the token in a file rather than on its command line, where
	// other users on the machine could read it from the process list.
	header, err := os.CreateTemp("", "fly-sprites-api-*")
	if err != nil {
		return fmt.Errorf("failed to create a temporary file: %w", err)
	}
	defer os.Remove(header.Name()) //nolint:errcheck

	_, werr := header.WriteString("Authorization: Bearer " + s.Token + "\n")
	if cerr := header.Close(); werr == nil {
		werr = cerr
	}

	if werr != nil {
		return fmt.Errorf("failed to write a temporary file: %w", werr)
	}

	// curl reports an HTTP error status only with --fail, which drops the
	// body, or --fail-with-body, which needs curl 7.76 and can't be given
	// with --fail. Have curl write the response headers to a file instead,
	// and read the status from there.
	statusFile, err := os.CreateTemp("", "fly-sprites-api-headers-*")
	if err != nil {
		return fmt.Errorf("failed to create a temporary file: %w", err)
	}
	statusFile.Close()                 //nolint:errcheck
	defer os.Remove(statusFile.Name()) //nolint:errcheck

	fmt.Fprintf(ios.ErrOut, "URL: %s\n\n", url)

	// curl prints a progress meter when its output is piped. -sS drops it,
	// and curl's warnings, but keeps its errors. On a terminal curl is left
	// as it is, so warnings such as the one about binary output still show.
	// Options after it, such as -v, still apply.
	curlFlags := []string{"-H", "@" + header.Name(), "-D", statusFile.Name(), url}
	if !ios.IsStdoutTTY() {
		curlFlags = append([]string{"-sS"}, curlFlags...)
	}

	cmd := exec.CommandContext(ctx, curl, append(curlFlags, curlArgs...)...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = ios.Out
	cmd.Stderr = ios.ErrOut

	var exitErr *exec.ExitError

	switch err := cmd.Run(); {
	case err == nil:
		if status := lastHTTPStatus(statusFile.Name()); status >= 400 {
			if ios.IsStdoutTTY() {
				// The body may not end in a newline.
				fmt.Fprintln(ios.ErrOut)
			}

			fmt.Fprintf(ios.ErrOut, "The Sprites API answered with HTTP %d\n", status)

			// curl's own status for an HTTP error under --fail.
			return &flyerr.ExitCodeError{Code: 22}
		}

		return nil
	case errors.As(err, &exitErr):
		// curl has already reported what went wrong.
		return &flyerr.ExitCodeError{Code: localExitCode(ctx, exitErr)}
	default:
		return err
	}
}

// localExitCode is the status to exit with for a local command that failed.
// A command ended by a signal has no exit code of its own (ExitCode is -1),
// so report it the way a shell does: 130 for an interrupt, 128 plus the
// signal otherwise.
func localExitCode(ctx context.Context, exitErr *exec.ExitError) int {
	if code := exitErr.ExitCode(); code >= 0 {
		return code
	}

	if ctx.Err() != nil {
		return interruptedExitCode
	}

	if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}

	return 1
}

// lastHTTPStatus returns the status of the last response in a file of
// headers curl wrote with -D, the one after any redirects and interim
// responses. It returns 0 when there is none, as when the user's own -D took
// the headers elsewhere.
func lastHTTPStatus(path string) int {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}

	status := 0

	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.HasPrefix(fields[0], "HTTP/") {
			continue
		}

		if code, err := strconv.Atoi(fields[1]); err == nil {
			status = code
		}
	}

	return status
}

// apiPath maps the path given to `api` onto an API path.
func apiPath(path, sprite string) string {
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}

	switch {
	case path == "/v1" || strings.HasPrefix(path, "/v1/"):
		return path
	case sprite != "":
		return "/v1/sprites/" + sprite + path
	default:
		return "/v1" + path
	}
}
