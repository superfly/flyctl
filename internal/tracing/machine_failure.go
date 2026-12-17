package tracing

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type ignoreFailureSiteKey struct{}

// WithoutMachineFailureSite keeps the HTTP trace of a best-effort lookup
// without marking its caller as the source of a command failure.
func WithoutMachineFailureSite(ctx context.Context) context.Context {
	return context.WithValue(ctx, ignoreFailureSiteKey{}, true)
}

// MachineFailureSite marks the return site on the current workflow span.
// Do not export arbitrary labels, filenames, environment, prompts or errors.
// Keep the original error identity for callers and workflow classification.
func MachineFailureSite(ctx context.Context, site string, err error) error {
	if err == nil || ctx.Value(workflowContextKey{}) == nil || ctx.Value(ignoreFailureSiteKey{}) != nil {
		return err
	}
	switch site {
	case "config.list", "config.rebuild", "config.release_missing", "config.release_error", "config.recovery", "config.platform",
		"scale.process_group", "scale.region", "scale.volumes", "scale.guest", "scale.plan", "scale.environment",
		"scale.non_interactive", "scale.confirm", "scale.leases", "scale.execute",
		"machine.files", "machine.container", "machine.cache_disk", "machine.environment", "machine.metadata", "machine.services",
		"machine.mounts", "machine.image", "machine.autostop", "machine.no_changes", "machine.non_interactive", "machine.confirm",
		"ip.declined", "ip.non_interactive", "ip.confirm",
		"secrets.app", "secrets.machines", "secrets.config", "secrets.plan":
		trace.SpanFromContext(ctx).SetAttributes(attribute.String("workflow.failure.site", site))
	}

	return err
}
