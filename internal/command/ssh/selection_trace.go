package ssh

import (
	"context"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/iostreams"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Selection can return before WithSSHSession runs. Keep request intent
// distinct from a session that actually opened or allocated a remote PTY.
func recordSelectionRequest(ctx context.Context) {
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return
	}
	mode := "shell"
	if flag.GetString(ctx, "command") != "" {
		mode = "exec"
	}
	span.SetAttributes(
		attribute.String("ssh.selection.mode", mode),
		attribute.Bool("ssh.selection.can_prompt", iostreams.FromContext(ctx).IsInteractive()),
		attribute.Bool("ssh.selection.pty_requested", flag.GetBool(ctx, "pty")),
		attribute.Bool("ssh.selection.select", flag.GetBool(ctx, "select")),
		attribute.Bool("ssh.selection.machine_specified", flag.IsSpecified(ctx, "machine")),
		attribute.Bool("ssh.selection.container_specified", flag.IsSpecified(ctx, "container")),
		attribute.Bool("ssh.selection.no_container", flag.GetBool(ctx, "no-container")),
		attribute.Bool("ssh.selection.region_filter", flag.GetRegion(ctx) != ""),
		attribute.Bool("ssh.selection.process_group_filter", flag.GetProcessGroup(ctx) != ""),
	)
}

// Only count candidates for the interactive picker after applying filters.
// A cached fallback after rate limiting cannot establish a live count.
func recordMachineChoices(ctx context.Context, span trace.Span, n int) {
	if span != nil && flag.GetBool(ctx, "select") {
		span.SetAttributes(attribute.String("ssh.selection.machine_choices", choiceCount(n)))
	}
}

func choiceCount(n int) string {
	switch n {
	case 0:
		return "zero"
	case 1:
		return "one"
	default:
		return "many"
	}
}
