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

// listRoles lists a cluster's group roles, waiting for a waking cluster.
func listRoles(ctx context.Context, clusterID string) (flaps.ManagedPostgresRoleList, error) {
	flapsClient := flapsutil.ClientFromContext(ctx)

	list, err := whileWaking(ctx, clusterID, func(ctx context.Context) (flaps.ManagedPostgresRoleList, error) {
		return flapsClient.ListManagedPostgresRoles(ctx, clusterID)
	})
	if err != nil {
		return flaps.ManagedPostgresRoleList{}, apiCallError(fmt.Sprintf("failed to list roles for cluster %s", clusterID), clusterID, false, err)
	}

	return list, nil
}

// listRoleMembers lists the direct members of a group role, waiting for a
// waking cluster.
func listRoleMembers(ctx context.Context, clusterID, role string) ([]flaps.ManagedPostgresRoleMember, error) {
	flapsClient := flapsutil.ClientFromContext(ctx)

	members, err := whileWaking(ctx, clusterID, func(ctx context.Context) ([]flaps.ManagedPostgresRoleMember, error) {
		return flapsClient.ListManagedPostgresRoleMembers(ctx, clusterID, role)
	})
	if err != nil {
		return nil, apiCallError(fmt.Sprintf("failed to list members of role %s in cluster %s", role, clusterID), clusterID, false, err)
	}

	return members, nil
}

// selectRole asks for one of the cluster's group roles.
func selectRole(ctx context.Context, clusterID string) (string, error) {
	list, err := listRoles(ctx, clusterID)
	if err != nil {
		return "", err
	}
	roles := list.Roles
	if len(roles) == 0 {
		return "", fmt.Errorf("no group roles in cluster %s", clusterID)
	}

	options := make([]string, 0, len(roles))
	for _, r := range roles {
		members := "members"
		if r.MemberCount == 1 {
			members = "member"
		}
		options = append(options, fmt.Sprintf("%s (%d %s)", r.Name, r.MemberCount, members))
	}

	var index int
	if err := prompt.Select(ctx, &index, "Select role:", "", options...); err != nil {
		return "", err
	}

	return roles[index].Name, nil
}

// roleJSON is a group role in roles list --json. Access is null when it isn't
// known.
type roleJSON struct {
	Name        string       `json:"name"`
	MemberCount int          `json:"member_count"`
	Access      []accessJSON `json:"access"`
}

// RunRolesList lists a cluster's group roles and the access each was given.
// It calls the Machines API only.
func RunRolesList(ctx context.Context, clusterID string) error {
	cfg := config.FromContext(ctx)
	io := iostreams.FromContext(ctx)
	out := io.Out

	list, err := listRoles(ctx, clusterID)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(list.Roles))
	for _, role := range list.Roles {
		names = append(names, role.Name)
	}
	access, err := accessByGrantee(ctx, clusterID, "group role", names)
	if err != nil {
		return err
	}
	roles := make([]roleJSON, 0, len(list.Roles))
	for _, role := range list.Roles {
		roles = append(roles, roleJSON{Name: role.Name, MemberCount: role.MemberCount, Access: access[role.Name]})
	}

	if cfg.JSONOutput {
		return render.JSON(out, roles)
	}

	if len(roles) == 0 {
		fmt.Fprintf(out, "No group roles in cluster %s\n", clusterID)
		if list.RoleCreationEnabled {
			fmt.Fprintln(out, "Create one with fly mpg roles create.")
		}
	} else {
		rows := make([][]string, 0, len(roles))
		for _, role := range roles {
			access := "-"
			if role.Access != nil {
				access = accessCell(role.Access)
			}
			rows = append(rows, []string{role.Name, fmt.Sprint(role.MemberCount), access})
		}
		if err := render.Table(out, "", rows, "Name", "Members", "Access"); err != nil {
			return err
		}
	}
	if !list.RoleCreationEnabled {
		fmt.Fprintln(io.ErrOut, "Group roles can't be created or given members on this cluster yet.")
	}

	return nil
}

// RunRolesMembers lists the direct members of a group role. It calls the
// Machines API only.
func RunRolesMembers(ctx context.Context, clusterID string) error {
	cfg := config.FromContext(ctx)
	out := iostreams.FromContext(ctx).Out

	role := flag.GetString(ctx, "role")
	if role == "" {
		var err error
		if role, err = selectRole(ctx, clusterID); err != nil {
			return err
		}
	}

	members, err := listRoleMembers(ctx, clusterID, role)
	if err != nil {
		return err
	}

	if cfg.JSONOutput {
		return render.JSON(out, members)
	}

	if len(members) == 0 {
		fmt.Fprintf(out, "Group role %s has no members\n", role)

		return nil
	}

	rows := make([][]string, 0, len(members))
	for _, member := range members {
		rows = append(rows, []string{member.Name})
	}

	return render.Table(out, "", rows, "Name")
}
