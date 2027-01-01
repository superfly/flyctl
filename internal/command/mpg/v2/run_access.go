package cmdv2

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/render"
	mpgv2 "github.com/superfly/flyctl/internal/uiex/mpg/v2"
	"github.com/superfly/flyctl/iostreams"
	"golang.org/x/sync/errgroup"
)

// GranteeKind is what a command gives access to. Its value is the name of the
// flag that names the grantee.
type GranteeKind string

const (
	GranteeRole GranteeKind = "role"
	GranteeUser GranteeKind = "username"
)

// accessJSON is one entry of a grantee's access, as the API lists it.
type accessJSON struct {
	Database string  `json:"database"`
	Schema   *string `json:"schema"`
	Level    *string `json:"level"`
}

// listAccess returns what grantee was given. notUpdatedYet(err) tells when
// the cluster doesn't have access management yet.
func listAccess(ctx context.Context, clusterID, grantee string) ([]accessJSON, error) {
	flapsClient := flapsutil.ClientFromContext(ctx)

	entries, err := whileWaking(ctx, clusterID, func(ctx context.Context) ([]flaps.ManagedPostgresAccess, error) {
		return flapsClient.ListManagedPostgresAccess(ctx, clusterID, grantee)
	})
	if err != nil {
		return nil, apiCallError(fmt.Sprintf("failed to list access for %s in cluster %s", grantee, clusterID), clusterID, false, err)
	}

	access := make([]accessJSON, 0, len(entries))
	for _, entry := range entries {
		var level *string
		if entry.Level != "" {
			level = fly.Pointer(string(entry.Level))
		}
		access = append(access, accessJSON{Database: entry.Database, Schema: entry.Schema, Level: level})
	}

	return access, nil
}

// accessCell shows a grantee's access in a table.
func accessCell(access []accessJSON) string {
	if len(access) == 0 {
		return "none"
	}

	cells := make([]string, 0, len(access))
	for _, entry := range access {
		target, level := entry.Database, "unknown"
		if entry.Schema != nil {
			target += "." + *entry.Schema
		}
		if entry.Level != nil {
			level = *entry.Level
		}
		cells = append(cells, fmt.Sprintf("%s (%s)", target, level))
	}

	return strings.Join(cells, ", ")
}

// maxAccessLookups is how many grantees' access a list looks up at a time.
const maxAccessLookups = 10

// accessByGrantee looks up the access of each grantee of a list. what names
// them in messages, such as "group role". A grantee is missing from the result
// when its access isn't known, and stderr says why: the list itself is never
// lost to a failed lookup. A grantee deleted since the list was read is
// skipped. Any other failure stops the lookups, those under way included.
func accessByGrantee(ctx context.Context, clusterID, what string, grantees []string) (map[string][]accessJSON, error) {
	known := make(map[string][]accessJSON, len(grantees))
	deleted := make(map[string]error)
	var mu sync.Mutex // guards known and deleted
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(maxAccessLookups)
	for _, grantee := range grantees {
		group.Go(func() error {
			if groupCtx.Err() != nil {
				return groupCtx.Err()
			}
			access, err := listAccess(groupCtx, clusterID, grantee)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				known[grantee] = access
			case granteeNotFound(err):
				deleted[grantee] = err
			default:
				return err
			}

			return nil
		})
	}
	failure := group.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	errOut := iostreams.FromContext(ctx).ErrOut
	jsonOutput := config.FromContext(ctx).JSONOutput
	for _, grantee := range grantees {
		if err := deleted[grantee]; err != nil {
			fmt.Fprintf(errOut, "Warning: %v\n", err)
		}
	}
	switch {
	case failure == nil:
		return known, nil
	case notUpdatedYet(failure):
		if !jsonOutput {
			fmt.Fprintln(errOut, "This cluster doesn't report access yet.")
		}

		return known, nil
	}

	fmt.Fprintf(errOut, "Warning: %v\n", failure)
	// The failure already names one grantee.
	if remaining := len(grantees) - len(known) - len(deleted) - 1; remaining > 0 {
		if remaining > 1 {
			what += "s"
		}
		unknown := "-"
		if jsonOutput {
			unknown = "null"
		}
		fmt.Fprintf(errOut, "The access of the remaining %d %s was not checked, so %s doesn't mean no access.\n", remaining, what, unknown)
	}

	return known, nil
}

// granteeNotFound reports whether the API answered that the grantee doesn't
// exist. Its other 404s are about the cluster or the route, and so about every
// grantee.
func granteeNotFound(err error) bool {
	return errors.Is(err, flaps.ErrFlapsNotFound) && !useLegacyAPI(err)
}

// CheckAccessFlags refuses the flags of grant, or of revoke, that can't work,
// before any lookup.
func CheckAccessFlags(ctx context.Context, kind GranteeKind, grant bool) error {
	if flag.IsSpecified(ctx, "schema") {
		if flag.GetString(ctx, "schema") == "" {
			return errors.New("--schema can't be empty; leave it out for the whole database")
		}
		if flag.GetString(ctx, "database") == "" {
			return errors.New("--schema needs --database")
		}
	}

	required := []string{string(kind), "database"}
	if grant {
		switch level := flag.GetString(ctx, "level"); flaps.ManagedPostgresAccessLevel(level) {
		case "", flaps.ManagedPostgresAccessLevelRead, flaps.ManagedPostgresAccessLevelReadWrite:
		default:
			return fmt.Errorf("invalid level %q. Must be one of: read, read_write", level)
		}
		required = append(required, "level")
	}

	return CheckRequiredFlags(ctx, required...)
}

// accessTarget names what access covers.
func accessTarget(database, schema string) string {
	if schema == "" {
		return "database " + database
	}

	return fmt.Sprintf("schema %s of database %s", schema, database)
}

// schemaPointer is schema as the API takes it: nil for the whole database.
func schemaPointer(schema string) *string {
	if schema == "" {
		return nil
	}

	return &schema
}

// accessGrantee returns the grantee the kind's flag names, or asks for one.
// user is the custom user that was picked from the list, and nil otherwise.
func accessGrantee(ctx context.Context, clusterID string, kind GranteeKind) (string, *mpgv2.User, error) {
	if grantee := flag.GetString(ctx, string(kind)); grantee != "" {
		return grantee, nil, nil
	}
	if kind == GranteeRole {
		role, err := selectRole(ctx, clusterID)

		return role, nil, err
	}

	user, err := selectCustomUser(ctx, clusterID)
	if err != nil {
		return "", nil, err
	}

	return user.Name, &user, nil
}

// selectAccessDatabase asks for the database to give access to. A limited
// user can only be given access to the databases it can connect to.
func selectAccessDatabase(ctx context.Context, clusterID string, user *mpgv2.User) (string, error) {
	var names []string
	if user != nil && user.DatabasesLimited {
		if len(user.Databases) == 0 {
			return "", noDatabasesError(user)
		}
		names = user.Databases
	} else {
		databases, err := whileWaking(ctx, clusterID, func(ctx context.Context) ([]mpgv2.Database, error) {
			return listDatabasesPublicFirst(ctx, flapsutil.ClientFromContext(ctx), mpgv2.ClientFromContext(ctx), clusterID)
		})
		if err != nil {
			return "", apiCallError("failed to list databases", clusterID, false, err)
		}
		if len(databases) == 0 {
			return "", fmt.Errorf("no databases found in cluster %s", clusterID)
		}
		for _, database := range databases {
			names = append(names, database.Name)
		}
	}

	var index int
	if err := prompt.Select(ctx, &index, "Select database:", "", names...); err != nil {
		return "", err
	}

	return names[index], nil
}

func selectAccessLevel(ctx context.Context) (string, error) {
	levels := []string{string(flaps.ManagedPostgresAccessLevelRead), string(flaps.ManagedPostgresAccessLevelReadWrite)}

	var index int
	if err := prompt.Select(ctx, &index, "Select access level:", "", levels...); err != nil {
		return "", err
	}

	return levels[index], nil
}

// withAddDatabaseHint adds, to a refused grant, the command that lets a
// limited user connect to database. set-databases replaces the whole list, so
// the command names every database the user has now. It is only added for a
// database the cluster lists: it would fail for any other one.
func withAddDatabaseHint(ctx context.Context, clusterID, username, database string, err error) error {
	var flapsErr *flaps.FlapsError
	if !errors.As(err, &flapsErr) || flapsErr.ResponseStatusCode != http.StatusBadRequest {
		return err
	}
	user, listErr := findLimitedUser(ctx, clusterID, username)
	if listErr != nil || user == nil || slices.Contains(user.Databases, database) {
		return err
	}
	databases, listErr := listDatabasesPublicFirst(ctx, flapsutil.ClientFromContext(ctx), mpgv2.ClientFromContext(ctx), clusterID)
	if listErr != nil || !slices.ContainsFunc(databases, func(d mpgv2.Database) bool { return d.Name == database }) {
		return err
	}

	hint := fmt.Sprintf("Add it with: fly mpg users set-databases %s --username %s", clusterID, username)
	for _, name := range append(slices.Clone(user.Databases), database) {
		hint += " --database " + name
	}

	return flyerr.WithSuggestion(err, hint)
}

// accessTargetJSON is the access a revoke removed, printed with --json.
type accessTargetJSON struct {
	Grantee  string  `json:"grantee"`
	Database string  `json:"database"`
	Schema   *string `json:"schema"`
}

// accessGrantJSON is the access a grant gave, printed with --json.
type accessGrantJSON struct {
	accessTargetJSON
	Level string `json:"level"`
}

// RunAccessGrant gives a group role or a custom user access to a database, or
// to one schema of it.
func RunAccessGrant(ctx context.Context, clusterID string, kind GranteeKind) error {
	out := iostreams.FromContext(ctx).Out
	flapsClient := flapsutil.ClientFromContext(ctx)

	grantee, user, err := accessGrantee(ctx, clusterID, kind)
	if err != nil {
		return err
	}
	database := flag.GetString(ctx, "database")
	if database == "" {
		if database, err = selectAccessDatabase(ctx, clusterID, user); err != nil {
			return err
		}
	}
	level := flag.GetString(ctx, "level")
	if level == "" {
		if level, err = selectAccessLevel(ctx); err != nil {
			return err
		}
	}
	schema := flag.GetString(ctx, "schema")

	// The call sets the level, so running it again is safe.
	err = writeWhileWaking(ctx, clusterID, func(ctx context.Context) error {
		return flapsClient.SetManagedPostgresAccess(ctx, clusterID, flaps.SetManagedPostgresAccessRequest{
			Grantee:  grantee,
			Database: database,
			Schema:   schemaPointer(schema),
			Level:    flaps.ManagedPostgresAccessLevel(level),
		})
	})
	if err != nil {
		callErr := apiCallError(fmt.Sprintf("failed to give %s access to %s in cluster %s", grantee, accessTarget(database, schema), clusterID), clusterID, true, err)
		if kind == GranteeUser {
			return withAddDatabaseHint(ctx, clusterID, grantee, database, callErr)
		}

		return callErr
	}

	if config.FromContext(ctx).JSONOutput {
		return render.JSON(out, accessGrantJSON{
			accessTargetJSON: accessTargetJSON{Grantee: grantee, Database: database, Schema: schemaPointer(schema)},
			Level:            level,
		})
	}

	fmt.Fprintf(out, "%s now has %s access to %s in cluster %s\n", grantee, level, accessTarget(database, schema), clusterID)
	fmt.Fprintln(out, "This covers the tables and sequences that schema_admin owns, including ones it creates later. Those owned by other roles are skipped.")

	return nil
}

// selectAccess asks for one of the entries of what grantee was given.
func selectAccess(ctx context.Context, clusterID, grantee string) (accessJSON, error) {
	access, err := listAccess(ctx, clusterID, grantee)
	if err != nil {
		return accessJSON{}, err
	}
	if len(access) == 0 {
		return accessJSON{}, fmt.Errorf("%s has no access to remove in cluster %s", grantee, clusterID)
	}

	options := make([]string, 0, len(access))
	for _, entry := range access {
		options = append(options, accessCell([]accessJSON{entry}))
	}

	var index int
	if err := prompt.Select(ctx, &index, "Select the access to remove:", "", options...); err != nil {
		return accessJSON{}, err
	}

	return access[index], nil
}

// RunAccessRevoke removes a group role's or a custom user's access to a
// database, or to one schema of it.
func RunAccessRevoke(ctx context.Context, clusterID string, kind GranteeKind) error {
	out := iostreams.FromContext(ctx).Out
	flapsClient := flapsutil.ClientFromContext(ctx)

	grantee, _, err := accessGrantee(ctx, clusterID, kind)
	if err != nil {
		return err
	}
	database, schema := flag.GetString(ctx, "database"), flag.GetString(ctx, "schema")
	if database == "" {
		entry, err := selectAccess(ctx, clusterID, grantee)
		if err != nil {
			return err
		}
		database = entry.Database
		if entry.Schema != nil {
			schema = *entry.Schema
		}
	}

	if ok, err := confirmed(ctx, "Remove %s's access to %s in cluster %s?", grantee, accessTarget(database, schema), clusterID); !ok || err != nil {
		return err
	}

	err = writeWhileWaking(ctx, clusterID, func(ctx context.Context) error {
		return flapsClient.RemoveManagedPostgresAccess(ctx, clusterID, grantee, database, schemaPointer(schema))
	})
	if err != nil {
		return apiCallError(fmt.Sprintf("failed to remove %s's access to %s in cluster %s", grantee, accessTarget(database, schema), clusterID), clusterID, true, err)
	}

	if config.FromContext(ctx).JSONOutput {
		return render.JSON(out, accessTargetJSON{Grantee: grantee, Database: database, Schema: schemaPointer(schema)})
	}

	fmt.Fprintf(out, "Removed %s's access to %s in cluster %s\n", grantee, accessTarget(database, schema), clusterID)
	fmt.Fprintln(out, "What it has from group roles, or on tables and sequences that schema_admin doesn't own, isn't removed.")

	return nil
}
