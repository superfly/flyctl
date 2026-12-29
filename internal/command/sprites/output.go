package sprites

import (
	"context"
	"io"

	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagnames"
	"github.com/superfly/flyctl/iostreams"
)

// userAgent identifies flyctl, and its version, to the Sprites API.
func userAgent() string {
	return buildinfo.UserAgent()
}

// jsonOutput reports whether the command should print its result as JSON:
// with --json, or with FLY_JSON set, as for other fly commands. Only commands
// that take --json ask.
func jsonOutput(ctx context.Context) bool {
	return flag.GetBool(ctx, flagnames.JSONOutput) || config.FromContext(ctx).JSONOutput
}

// progressOut is where a command reports progress, such as "Stopping sprite
// dev...": stdout normally, and stderr when stdout carries the JSON result.
func progressOut(ctx context.Context) io.Writer {
	ios := iostreams.FromContext(ctx)
	if jsonOutput(ctx) {
		return ios.ErrOut
	}

	return ios.Out
}
