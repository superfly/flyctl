package cmdv2

import (
	"context"
	"fmt"

	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/render"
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

// confirmed asks before a destructive command goes on, unless --yes was
// passed. A "no" is not an error.
func confirmed(ctx context.Context, format string, args ...any) (bool, error) {
	if flag.GetYes(ctx) {
		return true, nil
	}
	if config.FromContext(ctx).JSONOutput {
		return false, prompt.NonInteractiveError("--yes flag must be specified when using --json")
	}
	ok, err := prompt.Confirmf(ctx, format, args...)
	if prompt.IsNonInteractive(err) {
		return false, prompt.NonInteractiveError("--yes flag must be specified when not running interactively")
	}

	return ok, err
}

// roleNameJSON is the role a delete removed, printed with --json.
type roleNameJSON struct {
	Name string `json:"name"`
}

// RunRolesCreate creates a group role.
func RunRolesCreate(ctx context.Context, clusterID string) error {
	out := iostreams.FromContext(ctx).Out
	flapsClient := flapsutil.ClientFromContext(ctx)

	role := flag.GetString(ctx, "role")
	if role == "" {
		if err := prompt.String(ctx, &role, "Role name:", "", true); err != nil {
			return err
		}
	}

	created, err := whileWaking(ctx, clusterID, func(ctx context.Context) (flaps.ManagedPostgresRole, error) {
		return flapsClient.CreateManagedPostgresRole(ctx, clusterID, role)
	})
	if err != nil {
		return apiCallError(fmt.Sprintf("failed to create role %s in cluster %s", role, clusterID), clusterID, true, err)
	}

	if config.FromContext(ctx).JSONOutput {
		return render.JSON(out, created)
	}

	fmt.Fprintf(out, "Group role %s created in cluster %s\n", role, clusterID)
	fmt.Fprintf(out, "Give it access: fly mpg roles grant %s --role %s --database <database> --level read\n", clusterID, role)
	fmt.Fprintf(out, "Add a member:   fly mpg roles add-member %s --role %s --member <user>\n", clusterID, role)

	return nil
}

// RunRolesDelete deletes a group role.
func RunRolesDelete(ctx context.Context, clusterID string) error {
	out := iostreams.FromContext(ctx).Out
	flapsClient := flapsutil.ClientFromContext(ctx)

	role := flag.GetString(ctx, "role")
	if role == "" {
		var err error
		if role, err = selectRole(ctx, clusterID); err != nil {
			return err
		}
	}

	if ok, err := confirmed(ctx, "Delete group role %s from cluster %s? Its members lose the access it gives them.", role, clusterID); !ok || err != nil {
		return err
	}

	err := writeWhileWaking(ctx, clusterID, func(ctx context.Context) error {
		return flapsClient.DeleteManagedPostgresRole(ctx, clusterID, role)
	})
	if err != nil {
		return apiCallError(fmt.Sprintf("failed to delete role %s from cluster %s", role, clusterID), clusterID, true, err)
	}

	if config.FromContext(ctx).JSONOutput {
		return render.JSON(out, roleNameJSON{Name: role})
	}

	fmt.Fprintf(out, "Group role %s deleted from cluster %s\n", role, clusterID)

	return nil
}
