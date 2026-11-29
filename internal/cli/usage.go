package cli

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/iostreams"
)

// usageError marks an error cobra raised before the command ran: a bad flag
// or wrong positional arguments. Run prints a pointer to --help after these.
type usageError struct{ error }

func (e usageError) Unwrap() error { return e.error }

// prepareUsageErrors stops cobra printing the usage block itself and tags the
// errors that should be followed by one. Cobra prints usage to stdout, where
// it ends up in whatever a script or agent parses, and a command like
// `fly deploy` has 15 KB of it. Run prints the hint on stderr instead.
//
// Setting SilenceUsage on root covers every subcommand: cobra skips usage if
// either the failing command or root has it set.
func prepareUsageErrors(root *cobra.Command) {
	root.SilenceUsage = true
	root.SetFlagErrorFunc(flagError)

	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		if args := c.Args; args != nil {
			c.Args = func(cmd *cobra.Command, a []string) error {
				if err := args(cmd, a); err != nil {
					return usageError{err}
				}

				return nil
			}
		}

		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(root)
}

var unknownJSONFlag = regexp.MustCompile(`^unknown (flag: --json$|shorthand flag: 'j' in -)`)

// flagError tags flag parse errors. When the unknown flag is --json or -j on a
// command that has no JSON output, it says so: "unknown shorthand flag: 'j'"
// doesn't tell an agent that adds --json by habit what went wrong.
func flagError(cmd *cobra.Command, err error) error {
	if cmd.Runnable() && unknownJSONFlag.MatchString(err.Error()) {
		err = flyerr.WithSuggestion(
			fmt.Errorf("%w (%s has no JSON output)", err, cmd.CommandPath()),
			fmt.Sprintf("Run it without --json or -j. Run '%s --help' for its flags.", cmd.CommandPath()),
		)
	}

	return usageError{err}
}

// printUsageHint follows a usage error with a pointer to --help on stderr: the
// full usage block when a person is watching stderr, one line otherwise.
// Errors that already carry a --help suggestion get nothing more.
func printUsageHint(io *iostreams.IOStreams, cmd *cobra.Command, err error, unknownCommand bool) {
	var uerr usageError
	if cmd == nil || (!unknownCommand && !errors.As(err, &uerr)) {
		return
	}

	if strings.Contains(flyerr.GetErrorSuggestion(err), "--help") {
		return
	}

	if io.IsStderrTTY() {
		fmt.Fprintln(io.ErrOut, cmd.UsageString())

		return
	}

	fmt.Fprintf(io.ErrOut, "Run '%s --help' for usage.\n", cmd.CommandPath())
}
