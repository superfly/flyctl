package cmdv2

import (
	"context"
	"fmt"

	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/iostreams"
)

// CheckRequiredFlags refuses a run that would have to ask for one of the
// named string flags with --json or without a terminal.
func CheckRequiredFlags(ctx context.Context, names ...string) error {
	jsonOutput := config.FromContext(ctx).JSONOutput
	if !jsonOutput && iostreams.FromContext(ctx).IsInteractive() {
		return nil
	}

	for _, name := range names {
		switch {
		case flag.GetString(ctx, name) != "":
		case jsonOutput:
			return prompt.NonInteractiveError(fmt.Sprintf("%s must be specified with --%s flag when using --json", name, name))
		default:
			return prompt.NonInteractiveError(fmt.Sprintf("%s must be specified with --%s flag when not running interactively", name, name))
		}
	}

	return nil
}
