package cmdv2

import (
	"context"
	"errors"
	"fmt"
	stdio "io"
	"net/http"
	"slices"
	"strings"

	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/tracing"
	uiexmpg "github.com/superfly/flyctl/internal/uiex/mpg"
	mpgv2 "github.com/superfly/flyctl/internal/uiex/mpg/v2"
	"github.com/superfly/flyctl/iostreams"
)

// managedPostgresUserRoleOptions lists the roles the CLI exposes to the user
// when prompting interactively, in the order they are presented. Keeping this
// derived from the flaps package constants ensures the prompt and the request
// body cannot drift from the API's accepted set.
var managedPostgresUserRoleOptions = []string{
	string(flaps.ManagedPostgresUserRoleSchemaAdmin),
	string(flaps.ManagedPostgresUserRoleWriter),
	string(flaps.ManagedPostgresUserRoleReader),
	string(flaps.ManagedPostgresUserRoleCustom),
}

// roleOptionLabels labels roles for a prompt. custom says it grants nothing,
// since that surprises people.
func roleOptionLabels(roles []string) []string {
	labels := make([]string, len(roles))
	for i, role := range roles {
		labels[i] = role
		if role == string(flaps.ManagedPostgresUserRoleCustom) {
			labels[i] = role + " (no access until you give it some)"
		}
	}

	return labels
}

func validateUserRole(role string) error {
	if slices.Contains(managedPostgresUserRoleOptions, role) {
		return nil
	}

	return fmt.Errorf("invalid role %q. Must be one of: %s", role, strings.Join(managedPostgresUserRoleOptions, ", "))
}

// userRoleOptions are the roles the prompt offers: the built-in ones, and
// custom when the cluster supports it.
func userRoleOptions(customSupported bool) []string {
	options := slices.Clone(builtInUserRoles)
	if customSupported {
		options = append(options, string(flaps.ManagedPostgresUserRoleCustom))
	}

	return options
}

// customUsersSupported reports whether the cluster can have custom users.
// When the users can't be listed it says yes: the API still refuses custom
// where it can't be done.
func customUsersSupported(ctx context.Context, clusterID string) bool {
	list, err := listUsersWithSupport(ctx, clusterID)

	return err != nil || list.CustomUsersSupported
}

// promptUserRole asks for a role when none was given, and checks it otherwise.
// customSupported is only called to ask.
func promptUserRole(ctx context.Context, role string, customSupported func() bool) (string, error) {
	if role != "" {
		return role, validateUserRole(role)
	}
	if !iostreams.FromContext(ctx).IsInteractive() {
		return "", prompt.NonInteractiveError("user role must be specified with --role flag when not running interactively")
	}

	options := userRoleOptions(customSupported())
	var roleIndex int
	if err := prompt.Select(ctx, &roleIndex, "Select user role:", "", roleOptionLabels(options)...); err != nil {
		return "", err
	}

	return options[roleIndex], nil
}

const (
	allDatabasesOption  = "All databases, including new ones"
	someDatabasesOption = "Only some databases"
)

// promptUserDatabases asks which databases a custom user can connect to. It
// returns nil for every database. A limited user starts on "Only some
// databases", even with none left, so Enter never widens its access; current
// is preselected.
func promptUserDatabases(ctx context.Context, clusterID string, limited bool, current []string) ([]string, error) {
	def := allDatabasesOption
	if limited {
		def = someDatabasesOption
	}

	var choice int
	if err := prompt.Select(ctx, &choice, "Which databases can the user connect to?", def, allDatabasesOption, someDatabasesOption); err != nil {
		return nil, err
	}
	if choice == 0 {
		return nil, nil
	}

	databases, err := whileWaking(ctx, clusterID, func(ctx context.Context) ([]mpgv2.Database, error) {
		return listDatabasesPublicFirst(ctx, flapsutil.ClientFromContext(ctx), mpgv2.ClientFromContext(ctx), clusterID)
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list databases: %w", err)
	}
	if len(databases) == 0 {
		return nil, fmt.Errorf("no databases found in cluster %s", clusterID)
	}

	names := make([]string, 0, len(databases))
	var preselected []int
	for i, database := range databases {
		names = append(names, database.Name)
		if slices.Contains(current, database.Name) {
			preselected = append(preselected, i)
		}
	}

	var picked []int
	if err := prompt.MultiSelect(ctx, &picked, "Select databases:", preselected, names...); err != nil {
		return nil, err
	}
	if len(picked) == 0 {
		return nil, errors.New("select at least one database")
	}

	selected := make([]string, 0, len(picked))
	for _, i := range picked {
		selected = append(selected, names[i])
	}

	return selected, nil
}

// CheckDatabasesFlag refuses a --database that names nothing. An empty value
// would otherwise read as "no limit".
func CheckDatabasesFlag(ctx context.Context) error {
	if !flag.IsSpecified(ctx, "database") {
		return nil
	}

	databases := flag.GetStringArray(ctx, "database")
	empty := func(database string) bool { return strings.TrimSpace(database) == "" }
	if len(databases) == 0 || slices.ContainsFunc(databases, empty) {
		return errors.New("--database can't be empty")
	}

	return nil
}

// databasesFlag returns --database sorted and without duplicates, or nil when
// it isn't given. The API rejects an empty list, so nil is what means every
// database.
func databasesFlag(ctx context.Context) []string {
	if !flag.IsSpecified(ctx, "database") {
		return nil
	}

	databases := slices.Clone(flag.GetStringArray(ctx, "database"))
	slices.Sort(databases)

	return slices.Compact(databases)
}

// publicUserToLegacy converts the public response to the legacy output shape.
func publicUserToLegacy(u flaps.ManagedPostgresUser) mpgv2.User {
	return mpgv2.User{
		Name:             u.Username,
		Role:             string(u.Role),
		Roles:            u.Roles,
		DatabasesLimited: u.DatabasesLimited,
		Databases:        u.Databases,
	}
}

// userRolesCell shows a user's customer roles. It is blank when the cluster
// doesn't report them, and "-" when the user has none.
func userRolesCell(roles []string) string {
	if roles == nil {
		return ""
	}
	if len(roles) == 0 {
		return "-"
	}

	return strings.Join(roles, ", ")
}

// userRoleLabel shows a user's built-in role, or "-" when it has none.
func userRoleLabel(role string) string {
	if role == "" {
		return "-"
	}

	return role
}

// userDatabasesCell shows which databases a user can reach. Users without a
// built-in role are reported as not limited, but their access comes from SQL
// grants, so it shows "unknown" for them.
func userDatabasesCell(limited bool, databases []string, role string) string {
	switch {
	case limited && len(databases) == 0:
		return "none"
	case limited:
		return strings.Join(databases, ", ")
	case role == "":
		return "unknown"
	default:
		return "all"
	}
}

// usersList is a cluster's users and what the list said about the cluster.
type usersList struct {
	Users []mpgv2.User
	// CustomUsersSupported is false when the older API answered: it doesn't say.
	CustomUsersSupported bool
	// Legacy is true when the older API answered. It has no access routes.
	Legacy bool
}

// listUsersWithSupport lists a cluster's users through the Machines API,
// waiting for a waking cluster, or through the older API.
func listUsersWithSupport(ctx context.Context, clusterID string) (usersList, error) {
	flapsClient := flapsutil.ClientFromContext(ctx)

	list, err := whileWaking(ctx, clusterID, func(ctx context.Context) (flaps.ManagedPostgresUserList, error) {
		return flapsClient.ListManagedPostgresUsersWithSupport(ctx, clusterID)
	})
	if useLegacyAPI(err) {
		response, legacyErr := mpgv2.ClientFromContext(ctx).ListUsers(ctx, clusterID)
		if legacyErr != nil {
			return usersList{}, legacyErr
		}

		return usersList{Users: response.Data, Legacy: true}, nil
	}
	if err != nil {
		return usersList{}, err
	}

	users := make([]mpgv2.User, 0, len(list.Users))
	for _, user := range list.Users {
		users = append(users, publicUserToLegacy(user))
	}

	return usersList{Users: users, CustomUsersSupported: list.CustomUsersSupported}, nil
}

func listUsers(ctx context.Context, clusterID string) ([]mpgv2.User, error) {
	list, err := listUsersWithSupport(ctx, clusterID)

	return list.Users, err
}

// userJSON is a user as users list --json prints it. access is null unless
// the user is a custom one and its access is known.
type userJSON struct {
	mpgv2.User
	Access []accessJSON `json:"access"`
}

func RunUsersList(ctx context.Context, clusterID string) error {
	cfg := config.FromContext(ctx)
	io := iostreams.FromContext(ctx)
	out := io.Out
	list, err := listUsersWithSupport(ctx, clusterID)
	if err != nil {
		return fmt.Errorf("failed to list users for cluster %s: %w", clusterID, err)
	}

	// Only custom users are given access of their own, and the older API has
	// no routes for it.
	var customUsers []string
	for _, user := range list.Users {
		if user.Role == string(flaps.ManagedPostgresUserRoleCustom) && !list.Legacy {
			customUsers = append(customUsers, user.Name)
		}
	}
	access, err := accessByGrantee(ctx, clusterID, "custom user", customUsers)
	if err != nil {
		return err
	}
	users := make([]userJSON, 0, len(list.Users))
	for _, user := range list.Users {
		users = append(users, userJSON{User: user, Access: access[user.Name]})
	}

	if cfg.JSONOutput {
		// roles stays null when not reported; databases is always a list.
		for i := range users {
			if users[i].Databases == nil {
				users[i].Databases = []string{}
			}
		}

		return render.JSON(out, users)
	}

	if len(users) == 0 {
		fmt.Fprintf(out, "No users found for cluster %s\n", clusterID)

		return nil
	}

	rolesReported := true
	rows := make([][]string, 0, len(users))
	for _, user := range users {
		if user.Roles == nil {
			rolesReported = false
		}
		access := "-"
		if user.Access != nil {
			access = accessCell(user.Access)
		}
		rows = append(rows, []string{
			user.Name,
			userRoleLabel(user.Role),
			userRolesCell(user.Roles),
			userDatabasesCell(user.DatabasesLimited, user.Databases, user.Role),
			access,
		})
	}

	if err := render.Table(out, "", rows, "Name", "Role", "Roles", "Databases", "Access"); err != nil {
		return err
	}
	if !rolesReported {
		fmt.Fprintln(io.ErrOut, "This cluster doesn't report group roles yet.")
	}

	return nil
}

func RunUsersCreate(ctx context.Context, clusterID string) error {
	out := iostreams.FromContext(ctx).Out

	username := flag.GetString(ctx, "username")
	if username == "" {
		io := iostreams.FromContext(ctx)
		if !io.IsInteractive() {
			return prompt.NonInteractiveError("username must be specified with --username flag when not running interactively")
		}
		err := prompt.String(ctx, &username, "Enter username:", "", true)
		if err != nil {
			return err
		}
		if username == "" {
			return fmt.Errorf("username cannot be empty")
		}
	}

	databases := databasesFlag(ctx)
	role := flag.GetString(ctx, "role")
	if role == "" && databases != nil {
		// custom is the only role --database allows.
		role = string(flaps.ManagedPostgresUserRoleCustom)
		fmt.Fprintln(out, "Using role custom, the only role that can be limited to databases.")
	}
	role, err := promptUserRole(ctx, role, func() bool { return customUsersSupported(ctx, clusterID) })
	if err != nil {
		return err
	}

	isCustom := role == string(flaps.ManagedPostgresUserRoleCustom)
	if isCustom && databases == nil && !flag.GetBool(ctx, "all-databases") && iostreams.FromContext(ctx).IsInteractive() {
		if databases, err = promptUserDatabases(ctx, clusterID, false, nil); err != nil {
			return err
		}
	}

	fmt.Fprintf(out, "Creating user %s with role %s in cluster %s...\n", username, role, clusterID)

	user, err := createUserPublicFirst(ctx, flapsutil.ClientFromContext(ctx), mpgv2.ClientFromContext(ctx), clusterID, username, role, databases)
	if err != nil {
		return fmt.Errorf("failed to create user: %w", withNotChangedHint(err))
	}
	if user.Name == "" {
		return fmt.Errorf("failed to create user: %w", uiexmpg.NoUserError(clusterID, 0, nil))
	}

	fmt.Fprintf(out, "User created successfully!\n")
	fmt.Fprintf(out, "  Name: %s\n", user.Name)
	fmt.Fprintf(out, "  Role: %s\n", user.Role)
	fmt.Fprintf(out, "  Databases: %s\n", userDatabasesCell(user.DatabasesLimited, user.Databases, user.Role))
	if isCustom {
		fmt.Fprintln(out, "custom users can't read or write anything until they get access. Give it with:")
		fmt.Fprintf(out, "  fly mpg users grant %s --username %s --database <database> --level read\n", clusterID, user.Name)
	}

	return nil
}

func RunUsersSetRole(ctx context.Context, clusterID string) error {
	out := iostreams.FromContext(ctx).Out
	flapsClient := flapsutil.ClientFromContext(ctx)

	username := flag.GetString(ctx, "username")
	// user is the picked user and picked the list it came from, so what the
	// list says about it is known without another one.
	var user *mpgv2.User
	var picked *usersList
	customSupported := func() bool { return customUsersSupported(ctx, clusterID) }
	if username == "" {
		io := iostreams.FromContext(ctx)
		if !io.IsInteractive() {
			return prompt.NonInteractiveError("username must be specified with --username flag when not running interactively")
		}

		// Get list of users to prompt from
		list, err := listUsersWithSupport(ctx, clusterID)
		if err != nil {
			return fmt.Errorf("failed to list users: %w", err)
		}
		users := list.Users
		picked = &list
		customSupported = func() bool { return list.CustomUsersSupported }

		if len(users) == 0 {
			return fmt.Errorf("no users found in cluster %s", clusterID)
		}

		// Format users as options: "username [role]"
		var userOptions []string
		for _, user := range users {
			userOptions = append(userOptions, fmt.Sprintf("%s [%s]", user.Name, userRoleLabel(user.Role)))
		}

		var userIndex int
		err = prompt.Select(ctx, &userIndex, "Select user:", "", userOptions...)
		if err != nil {
			return err
		}

		username = users[userIndex].Name
		user = &users[userIndex]
	}

	role, err := promptUserRole(ctx, flag.GetString(ctx, "role"), customSupported)
	if err != nil {
		return err
	}

	// Only custom users can be limited to databases.
	toBuiltIn := role != string(flaps.ManagedPostgresUserRoleCustom)
	if toBuiltIn && user != nil && user.DatabasesLimited {
		return flyerr.WithSuggestion(
			fmt.Errorf("user %s is limited to some databases, and only custom users can be", username),
			limitedUserHint(clusterID, username),
		)
	}

	if role == string(flaps.ManagedPostgresUserRoleCustom) && !flag.GetYes(ctx) {
		confirmed, err := confirmSetRoleCustom(ctx, clusterID, username, user)
		if err != nil || !confirmed {
			return err
		}
	}

	fmt.Fprintf(out, "Updating user %s role to %s in cluster %s...\n", username, role, clusterID)

	input := flaps.UpdateManagedPostgresUserRoleRequest{
		Role: role,
	}

	err = writeUser(ctx, "failed to update user role", clusterID,
		func(ctx context.Context) error {
			return flapsClient.UpdateManagedPostgresUserRole(ctx, clusterID, username, input)
		},
		func(ctx context.Context) error {
			return mpgv2.ClientFromContext(ctx).UpdateUserRole(ctx, clusterID, username, mpgv2.UpdateUserRoleInput(input))
		},
	)
	if err != nil {
		var flapsErr *flaps.FlapsError
		if toBuiltIn && errors.As(err, &flapsErr) && flapsErr.ResponseStatusCode == http.StatusBadRequest {
			return withRoleChangeHint(ctx, clusterID, username, picked, err)
		}

		return err
	}

	fmt.Fprintf(out, "User role updated successfully!\n")
	fmt.Fprintf(out, "  Name: %s\n", username)
	fmt.Fprintf(out, "  Role: %s\n", role)

	return nil
}

// writeAccessHint goes with a user change that neither API would make for a
// cluster that was found a moment ago.
const writeAccessHint = "Your token may not have write access to this cluster."

// writeUser changes a user through the Machines API, waiting for a waking
// cluster, or through the older API. what is "failed to <do something>".
func writeUser(ctx context.Context, what, clusterID string, public, legacy func(context.Context) error) error {
	publicErr := writeWhileWaking(ctx, clusterID, public)
	if !useLegacyAPI(publicErr) {
		return apiCallError(what, clusterID, true, publicErr)
	}

	err := legacy(ctx)
	if err == nil {
		return nil
	}
	err = fmt.Errorf("%s: %w", what, err)
	// Without the route, the token isn't the reason.
	if flapsutil.IsMissingRoute(publicErr) {
		return err
	}

	return flyerr.WithSuggestion(err, writeAccessHint)
}

// limitedUserHint names the command that lifts a user's database limit.
func limitedUserHint(clusterID, username string) string {
	return fmt.Sprintf("Give it every database first: fly mpg users set-databases %s --username %s --all-databases", clusterID, username)
}

// withRoleChangeHint adds, to a refused move to a built-in role, the command
// that removes what holds the user back. The API's text doesn't name it, so
// look at the user. picked is the list the user was picked from, or nil when
// it was named with --username and so wasn't listed yet. When the user can't
// be looked at, err stays as it is.
func withRoleChangeHint(ctx context.Context, clusterID, username string, picked *usersList, err error) error {
	if picked == nil {
		list, listErr := listUsersWithSupport(ctx, clusterID)
		if listErr != nil {
			return err
		}
		picked = &list
	}
	i := slices.IndexFunc(picked.Users, func(user mpgv2.User) bool { return user.Name == username })
	if i < 0 {
		return err
	}

	switch user := picked.Users[i]; {
	case user.DatabasesLimited:
		return flyerr.WithSuggestion(err, limitedUserHint(clusterID, username))
	case user.Role == string(flaps.ManagedPostgresUserRoleCustom) && !picked.Legacy:
		access, accessErr := listAccess(ctx, clusterID, username)
		if accessErr == nil && len(access) > 0 {
			return flyerr.WithSuggestion(err, "Remove its access first with fly mpg users revoke. It has: "+accessCell(access))
		}
	}

	return err
}

// builtInUserRoles are the roles that give access to every database on their
// own, without SQL grants.
var builtInUserRoles = []string{
	string(flaps.ManagedPostgresUserRoleSchemaAdmin),
	string(flaps.ManagedPostgresUserRoleWriter),
	string(flaps.ManagedPostgresUserRoleReader),
}

// confirmSetRoleCustom asks before a user becomes custom, which takes away
// access, unless the user is known to be custom already. user is the picked
// user, or nil to look it up by name. The list leaves out some users that have
// a role, and a user without a built-in role still has what schema public
// gives everyone, so both are asked about too.
func confirmSetRoleCustom(ctx context.Context, clusterID, username string, user *mpgv2.User) (bool, error) {
	if user == nil {
		users, err := listUsers(ctx, clusterID)
		if err != nil {
			return false, fmt.Errorf("failed to list users: %w", err)
		}
		if i := slices.IndexFunc(users, func(u mpgv2.User) bool { return u.Name == username }); i >= 0 {
			user = &users[i]
		}
	}
	switch {
	case user != nil && user.Role == string(flaps.ManagedPostgresUserRoleCustom):
		return true, nil
	case user != nil && slices.Contains(builtInUserRoles, user.Role):
		return confirmed(ctx, "Change %s from %s to custom in cluster %s? It loses all access until you give it some with fly mpg users grant.", username, user.Role, clusterID)
	default:
		return confirmed(ctx, "Change %s to custom in cluster %s? It may lose access it has through schema public or its current role.", username, clusterID)
	}
}

// userDatabasesLabel describes a user's databases in a picker.
func userDatabasesLabel(user mpgv2.User) string {
	switch {
	case !user.DatabasesLimited:
		return "all databases"
	case len(user.Databases) == 0:
		return "none"
	default:
		return strings.Join(user.Databases, ", ")
	}
}

// selectCustomUser asks for one of the cluster's custom users, the only ones
// that can be limited to databases.
func selectCustomUser(ctx context.Context, clusterID string) (mpgv2.User, error) {
	users, err := listUsers(ctx, clusterID)
	if err != nil {
		return mpgv2.User{}, fmt.Errorf("failed to list users: %w", err)
	}

	var customUsers []mpgv2.User
	var options []string
	for _, user := range users {
		if user.Role != string(flaps.ManagedPostgresUserRoleCustom) {
			continue
		}
		customUsers = append(customUsers, user)
		options = append(options, fmt.Sprintf("%s [%s]", user.Name, userDatabasesLabel(user)))
	}
	if len(customUsers) == 0 {
		return mpgv2.User{}, fmt.Errorf("no custom users in cluster %s; create one with fly mpg users create --role custom", clusterID)
	}

	var index int
	if err := prompt.Select(ctx, &index, "Select user:", "", options...); err != nil {
		return mpgv2.User{}, err
	}

	return customUsers[index], nil
}

// lookupCustomUser finds a custom user by name, to start the prompts from its
// current databases. Other users are refused before any prompt.
func lookupCustomUser(ctx context.Context, clusterID, username string) (mpgv2.User, error) {
	users, err := listUsers(ctx, clusterID)
	if err != nil {
		return mpgv2.User{}, fmt.Errorf("failed to list users: %w", err)
	}

	i := slices.IndexFunc(users, func(user mpgv2.User) bool { return user.Name == username })
	if i < 0 {
		return mpgv2.User{}, fmt.Errorf("user %q not found in cluster %s", username, clusterID)
	}
	if users[i].Role != string(flaps.ManagedPostgresUserRoleCustom) {
		return mpgv2.User{}, fmt.Errorf("user %q isn't a custom user; only custom users can be limited to databases", username)
	}

	return users[i], nil
}

// userDatabasesJSON is the access set-databases leaves in place, printed with
// --json.
type userDatabasesJSON struct {
	Name             string   `json:"name"`
	DatabasesLimited bool     `json:"databases_limited"`
	Databases        []string `json:"databases"`
}

// RunUsersSetDatabases limits a custom user to some databases, or gives it
// every database. It calls the Machines API only.
func RunUsersSetDatabases(ctx context.Context, clusterID string) error {
	io := iostreams.FromContext(ctx)
	out := io.Out
	flapsClient := flapsutil.ClientFromContext(ctx)

	databases := databasesFlag(ctx)
	allDatabases := flag.GetBool(ctx, "all-databases")
	if databases != nil && allDatabases {
		return errors.New("use either --database or --all-databases")
	}
	if databases == nil && !allDatabases && !io.IsInteractive() {
		return prompt.NonInteractiveError("--database or --all-databases must be specified when not running interactively")
	}

	username := flag.GetString(ctx, "username")
	var user mpgv2.User
	if username == "" {
		if !io.IsInteractive() {
			return prompt.NonInteractiveError("username must be specified with --username flag when not running interactively")
		}
		var err error
		if user, err = selectCustomUser(ctx, clusterID); err != nil {
			return err
		}
		username = user.Name
	} else if databases == nil && !allDatabases {
		var err error
		if user, err = lookupCustomUser(ctx, clusterID, username); err != nil {
			return err
		}
	}

	if databases == nil && !allDatabases {
		var current []string
		if user.DatabasesLimited {
			current = user.Databases
		}
		var err error
		if databases, err = promptUserDatabases(ctx, clusterID, user.DatabasesLimited, current); err != nil {
			return err
		}
	}

	req := flaps.SetManagedPostgresUserDatabasesRequest{
		DatabasesLimited: databases != nil,
		Databases:        databases,
	}

	// Only limiting ends sessions, so only limiting asks first.
	if req.DatabasesLimited && !flag.GetYes(ctx) {
		switch confirmed, err := prompt.Confirmf(ctx, "Limit %s to %s in cluster %s? Its sessions in other databases will be ended.", username, strings.Join(databases, ", "), clusterID); {
		case err == nil:
			if !confirmed {
				return nil
			}
		case prompt.IsNonInteractive(err):
			return prompt.NonInteractiveError("--yes flag must be specified when not running interactively")
		default:
			return err
		}
	}

	jsonOutput := config.FromContext(ctx).JSONOutput
	if !jsonOutput {
		fmt.Fprintf(out, "Updating databases for user %s in cluster %s...\n", username, clusterID)
	}

	err := writeWhileWaking(ctx, clusterID, func(ctx context.Context) error {
		return flapsClient.SetManagedPostgresUserDatabases(ctx, clusterID, username, req)
	})
	if err != nil {
		return apiCallError(fmt.Sprintf("failed to update databases for user %s", username), clusterID, true, err)
	}

	if jsonOutput {
		// The same fields and shape users list --json uses for a user:
		// databases is always a list, empty when the user isn't limited.
		databases := req.Databases
		if databases == nil {
			databases = []string{}
		}

		return render.JSON(out, userDatabasesJSON{
			Name:             username,
			DatabasesLimited: req.DatabasesLimited,
			Databases:        databases,
		})
	}

	fmt.Fprintf(out, "User databases updated successfully!\n")
	fmt.Fprintf(out, "  Name: %s\n", username)
	fmt.Fprintf(out, "  Databases: %s\n", userDatabasesCell(req.DatabasesLimited, req.Databases, string(flaps.ManagedPostgresUserRoleCustom)))

	return nil
}

func RunUsersDelete(ctx context.Context, clusterID string) error {
	out := iostreams.FromContext(ctx).Out
	io := iostreams.FromContext(ctx)
	colorize := io.ColorScheme()
	flapsClient := flapsutil.ClientFromContext(ctx)

	username := flag.GetString(ctx, "username")
	if username == "" {
		if !io.IsInteractive() {
			return prompt.NonInteractiveError("username must be specified with --username flag when not running interactively")
		}

		// Get list of users to prompt from
		users, err := listUsers(ctx, clusterID)
		if err != nil {
			return fmt.Errorf("failed to list users: %w", err)
		}

		if len(users) == 0 {
			return fmt.Errorf("no users found in cluster %s", clusterID)
		}

		// Format users as options: "username [role]"
		var userOptions []string
		for _, user := range users {
			userOptions = append(userOptions, fmt.Sprintf("%s [%s]", user.Name, userRoleLabel(user.Role)))
		}

		var userIndex int
		err = prompt.Select(ctx, &userIndex, "Select user to delete:", "", userOptions...)
		if err != nil {
			return err
		}

		username = users[userIndex].Name
	}

	if !flag.GetYes(ctx) {
		const msg = "Deleting a user is not reversible."
		fmt.Fprintln(io.ErrOut, colorize.Red(msg))

		switch confirmed, err := prompt.Confirmf(ctx, "Delete user %s from cluster %s?", username, clusterID); {
		case err == nil:
			if !confirmed {
				return nil
			}
		case prompt.IsNonInteractive(err):
			return prompt.NonInteractiveError("--yes flag must be specified when not running interactively")
		default:
			return err
		}
	}

	fmt.Fprintf(out, "Deleting user %s from cluster %s...\n", username, clusterID)

	err := writeUser(ctx, "failed to delete user", clusterID,
		func(ctx context.Context) error {
			return flapsClient.DeleteManagedPostgresUser(ctx, clusterID, username)
		},
		func(ctx context.Context) error {
			return mpgv2.ClientFromContext(ctx).DeleteUser(ctx, clusterID, username)
		},
	)
	if err != nil {
		return err
	}

	fmt.Fprintf(out, "User %s deleted successfully from cluster %s\n", username, clusterID)

	return nil
}

func RunUsersRotatePassword(ctx context.Context, clusterID string) error {
	cfg := config.FromContext(ctx)
	io := iostreams.FromContext(ctx)
	out := io.Out
	flapsClient := flapsutil.ClientFromContext(ctx)

	username := flag.GetString(ctx, "username")
	if username == "" {
		if cfg.JSONOutput {
			return prompt.NonInteractiveError("username must be specified with --username flag when using --json")
		}
		if !io.IsInteractive() {
			return prompt.NonInteractiveError("username must be specified with --username flag when not running interactively")
		}

		users, err := listUsers(ctx, clusterID)
		if err != nil {
			return fmt.Errorf("failed to list users: %w", err)
		}
		if len(users) == 0 {
			return fmt.Errorf("no users found in cluster %s", clusterID)
		}

		var userOptions []string
		for _, user := range users {
			userOptions = append(userOptions, fmt.Sprintf("%s [%s]", user.Name, userRoleLabel(user.Role)))
		}

		var userIndex int
		if err := prompt.Select(ctx, &userIndex, "Select user to rotate:", "", userOptions...); err != nil {
			return err
		}
		username = users[userIndex].Name
	}

	killSessions := flag.GetBool(ctx, "kill-sessions")
	if !flag.GetYes(ctx) {
		fmt.Fprintln(io.ErrOut, "Rotating a password cannot be undone. Applications using the old password will fail to open new connections. Update their DATABASE_URL secrets after rotation.")
		if killSessions {
			fmt.Fprintln(io.ErrOut, "Existing database sessions will also be terminated.")
		}
		if cfg.JSONOutput {
			return prompt.NonInteractiveError("--yes flag must be specified when using --json")
		}
		switch confirmed, err := prompt.Confirmf(ctx, "Rotate password for user %s in cluster %s?", username, clusterID); {
		case err == nil:
			if !confirmed {
				return nil
			}
		case prompt.IsNonInteractive(err):
			return prompt.NonInteractiveError("--yes flag must be specified when not running interactively")
		default:
			return err
		}
	}

	if !cfg.JSONOutput {
		fmt.Fprintf(out, "Rotating password for user %s in cluster %s...\n", username, clusterID)
	}

	creds, err := tracing.WorkflowStep(ctx, "rotate_password", func(ctx context.Context) (flaps.ManagedPostgresUserCredentials, error) {
		return flapsClient.RotateManagedPostgresUserPassword(ctx, clusterID, username, flaps.RotateManagedPostgresUserPasswordRequest{
			KillSessions: killSessions,
		})
	})
	if err != nil {
		var flapsErr *flaps.FlapsError
		ambiguous := true
		if errors.As(err, &flapsErr) {
			if passwordRotatedWithoutTerminatingSessions(flapsErr) {
				fmt.Fprintln(io.ErrOut, "Note: the password was rotated, but existing sessions could not be terminated. Existing sessions may still be active and need to be terminated manually.")
				current, recoveryErr := flapsClient.GetManagedPostgresUserCredentials(ctx, clusterID, username)
				if recoveryErr != nil || current.Username != username || current.Password == "" {
					return fmt.Errorf("password for user %s was rotated, but sessions could not be terminated and current credentials could not be retrieved. Retrieve them from the dashboard Connect tab or the Get User Credentials API (https://docs.fly.io/api/machines/postgres-clusters/get-user-credentials). Another rotation will change the password again.", username)
				}
				if err := renderRotatedUserCredentials(out, current, cfg.JSONOutput, false, true); err != nil {
					return fmt.Errorf("password for user %s was rotated, but existing sessions could not be terminated and the current credentials could not be displayed: %w", username, err)
				}

				return fmt.Errorf("failed to terminate existing sessions after rotating password for user %s", username)
			}
			if flapsErr.ResponseStatusCode >= 400 && flapsErr.ResponseStatusCode < 500 {
				ambiguous = false
			}
		}
		if ambiguous {
			fmt.Fprintln(io.ErrOut, "Note: the password may already have been rotated. Check current credentials in the dashboard Connect tab or through the Get User Credentials API (https://docs.fly.io/api/machines/postgres-clusters/get-user-credentials) before considering another rotation.")
			if killSessions {
				fmt.Fprintln(io.ErrOut, "Note: with --kill-sessions, session termination is a separate step from rotation and may not have completed.")
			}
		}

		return fmt.Errorf("failed to rotate password for user %s: %w", username, err)
	}

	return renderRotatedUserCredentials(out, creds, cfg.JSONOutput, killSessions, false)
}

func renderRotatedUserCredentials(out stdio.Writer, creds flaps.ManagedPostgresUserCredentials, jsonOutput, sessionsTerminated, recovered bool) error {
	if jsonOutput {
		return render.JSON(out, creds)
	}
	header := "Password rotated successfully!"
	if recovered {
		header = "Current credentials:"
	}
	if _, err := fmt.Fprintf(out, "%s\n  Username: %s\n  Password: %s\n", header, creds.Username, creds.Password); err != nil {
		return fmt.Errorf("password for user %s was rotated but could not be displayed: %w", creds.Username, err)
	}
	if sessionsTerminated {
		_, err := fmt.Fprintf(out, "Existing sessions for %s were terminated.\n", creds.Username)
		return err
	}

	return nil
}

// Only this structured server error confirms that rotation completed. Reject
// oversized or invalid bodies in full; a truncated prefix cannot confirm it.
func passwordRotatedWithoutTerminatingSessions(err *flaps.FlapsError) bool {
	const maxErrorBody = 64 * 1024
	if err.ResponseStatusCode < 500 || err.ResponseStatusCode >= 600 || len(err.ResponseBody) > maxErrorBody {
		return false
	}
	status := err.StatusCode()

	return status != nil && *status == "sessions_not_terminated"
}
