package cmdv2

import (
	"context"
	"errors"
	"fmt"
	"github.com/superfly/flyctl/internal/tracing"
	"net/url"
	"slices"
	"strings"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/appsecrets"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/prompt"
	uiexmpg "github.com/superfly/flyctl/internal/uiex/mpg"
	mpgv2 "github.com/superfly/flyctl/internal/uiex/mpg/v2"
	"github.com/superfly/flyctl/iostreams"
)

// attachUserRoleOptions are the roles attach offers for a new user. custom
// is left out: a new custom user can't read anything, so its DATABASE_URL
// would be of no use.
var attachUserRoleOptions = builtInUserRoles

// RunAttach attaches a managed Postgres cluster to an app.
func RunAttach(ctx context.Context, clusterID string) error {
	var (
		appName = appconfig.NameFromContext(ctx)
		io      = iostreams.FromContext(ctx)
	)

	flapsClient := flapsutil.ClientFromContext(ctx)
	legacyClient := mpgv2.ClientFromContext(ctx)

	variableName := flag.GetString(ctx, "variable-name")
	if variableName == "" {
		variableName = "DATABASE_URL"
	}

	// Check if the app already has the secret variable set, before any wait
	// or prompt.
	secrets, err := appsecrets.List(ctx, flapsClient, appName)
	if err != nil {
		return fmt.Errorf("failed retrieving secrets for app %s: %w", appName, err)
	}

	for _, secret := range secrets {
		if secret.Name == variableName {
			return secretAlreadySetError(appName, variableName)
		}
	}

	// Get cluster details and credentials. The public Machines API cluster show does
	// not expose credentials, so we always use the legacy client for the connection
	// URI and default DB name. This preserves the existing behavior.
	// A cluster paused for being idle wakes on this lookup, so wait for it
	// here: the user and database lookups below need it running too.
	clusterResp, err := mpgv2.GetAwakeClusterById(ctx, legacyClient, clusterID, io.Out)
	if err != nil {
		return fmt.Errorf("failed retrieving cluster %s: %w", clusterID, err)
	}

	// Username selection: flag > prompt (if interactive) > empty (use default credentials)
	username := flag.GetString(ctx, "username")
	// limitedUser is set when the chosen user is limited to some databases.
	// Only a users list that reports databases_limited true marks a user as
	// limited. A list from an API without database limits, such as the
	// postgresv2 fallback on older deployments, leaves the field out, so it
	// decodes to false and no user is checked.
	var limitedUser *mpgv2.User
	if username != "" {
		found, err := findLimitedUser(ctx, clusterID, username)
		if err != nil {
			return err
		}
		limitedUser = found
	} else if io.IsInteractive() {
		// Prompt for user selection
		users, err := listUsers(ctx, clusterID)
		if err != nil {
			return fmt.Errorf("failed to list users: %w", err)
		}

		var userOptions []string
		for _, user := range users {
			userOptions = append(userOptions, fmt.Sprintf("%s [%s]", user.Name, userRoleLabel(user.Role)))
		}
		// Add option to create new user
		userOptions = append(userOptions, "Create new user...")

		var userIndex int
		err = prompt.Select(ctx, &userIndex, "Select user:", "", userOptions...)
		if err != nil {
			return err
		}

		if userIndex == len(userOptions)-1 {
			// Create new user option selected
			var userInput string
			err = prompt.String(ctx, &userInput, "Enter username:", "", true)
			if err != nil {
				return err
			}
			if userInput == "" {
				return fmt.Errorf("username cannot be empty")
			}

			// Prompt for role selection
			var roleIndex int
			roleOptions := attachUserRoleOptions
			err = prompt.Select(ctx, &roleIndex, "Select user role:", "", roleOptions...)
			if err != nil {
				return err
			}
			role := roleOptions[roleIndex]

			fmt.Fprintf(io.Out, "Creating user %s with role %s...\n", userInput, role)

			user, err := createUserPublicFirst(ctx, flapsClient, legacyClient, clusterID, userInput, role, nil)
			if err != nil {
				return fmt.Errorf("failed to create user: %w", err)
			}

			fmt.Fprintf(io.Out, "User created successfully!\n")
			username = user.Name
		} else if len(users) > 0 {
			username = users[userIndex].Name
			if users[userIndex].DatabasesLimited {
				limitedUser = &users[userIndex]
			}
		}
		// If no users found and create wasn't selected, username remains empty
		// and will use default credentials.
	}

	// Database selection priority: flag > prompt result (if interactive) > empty (use default credentials from cluster).
	db := flag.GetString(ctx, "database")
	if limitedUser != nil && len(limitedUser.Databases) == 0 {
		return noDatabasesError(limitedUser)
	}
	if db == "" && io.IsInteractive() {
		dbOptions, canCreate, err := attachDatabaseChoices(ctx, flapsClient, legacyClient, clusterID, limitedUser)
		if err != nil {
			return err
		}
		if canCreate {
			dbOptions = append(dbOptions, "Create new database...")
		}

		var dbIndex int
		err = prompt.Select(ctx, &dbIndex, "Select database:", "", dbOptions...)
		if err != nil {
			return err
		}

		if canCreate && dbIndex == len(dbOptions)-1 {
			// Create new database option selected
			var dbName string
			err = prompt.String(ctx, &dbName, "Enter database name:", "", true)
			if err != nil {
				return err
			}
			if dbName == "" {
				return fmt.Errorf("database name cannot be empty")
			}

			fmt.Fprintf(io.Out, "Creating database %s...\n", dbName)

			err = createDatabasePublicFirst(ctx, flapsClient, legacyClient, clusterID, dbName)
			if err != nil {
				return fmt.Errorf("failed to create database: %w", err)
			}

			fmt.Fprintf(io.Out, "Database created successfully!\n")
			db = dbName
		} else {
			db = dbOptions[dbIndex]
		}
	}

	baseUri := clusterResp.Credentials.AppURI()
	if baseUri == "" {
		return fmt.Errorf("connection URI is empty; cannot attach without valid credentials")
	}

	var connectionUri string
	var user, password string

	if username != "" {
		creds, err := getUserCredentialsPublicFirst(ctx, flapsClient, legacyClient, clusterID, username)
		if err != nil {
			return fmt.Errorf("failed retrieving credentials for user %s: %w", username, err)
		}
		user = creds.User
		password = creds.Password
	} else {
		user = clusterResp.Credentials.User
		password = clusterResp.Credentials.Password
		// The default user can be made custom and limited to some
		// databases too, so it gets the same checks as -u.
		if limitedUser, err = findLimitedUser(ctx, clusterID, user); err != nil {
			return err
		}
		if limitedUser != nil && len(limitedUser.Databases) == 0 {
			return noDatabasesError(limitedUser)
		}
	}

	if db == "" {
		db = clusterResp.Credentials.DBName
	}
	if limitedUser != nil && !slices.Contains(limitedUser.Databases, db) {
		return flyerr.WithSuggestion(
			fmt.Errorf("user %s can't connect to database %s; it is limited to %s", limitedUser.Name, db, strings.Join(limitedUser.Databases, ", ")),
			"Pick one of those with --database, or change its databases with fly mpg users set-databases.",
		)
	}
	connectionUri, err = buildConnectionUri(baseUri, user, password, db)
	if err != nil {
		return fmt.Errorf("failed to build connection URI: %w", err)
	}

	// Write the secret.
	// Create the secret without overwriting one set since the check above.
	err = tracing.WorkflowPhase(ctx, "set_connection_secret", func(ctx context.Context) error {
		return appsecrets.Create(ctx, flapsClient, appName, variableName, connectionUri)
	})
	var saveErr *appsecrets.VersionSaveError
	switch {
	case errors.Is(err, appsecrets.ErrSecretExists):
		return secretAlreadySetError(appName, variableName)
	case errors.As(err, &saveErr):
		// The secret is set: finish the attachment rather than leave a
		// secret that blocks running attach again.
		fmt.Fprintf(io.ErrOut, "Warning: %s was set, but saving the app's secrets version locally failed, so a deploy may not see it until you run 'fly secrets sync': %v\n", variableName, err)
	case err != nil:
		return err
	}

	// Create attachment record to track the cluster-app relationship.
	attachInput := mpgv2.CreateAttachmentInput{
		AppName: appName,
	}
	err = tracing.WorkflowPhase(ctx, "record_attachment", func(ctx context.Context) error {
		return createAttachmentPublicFirst(ctx, flapsClient, legacyClient, clusterID, attachInput)
	})
	if err != nil {
		// Attachment is warning-only; the secret was set successfully.
		fmt.Fprintf(io.ErrOut, "Warning: failed to create attachment record: %v\n", err)
	}

	fmt.Fprintf(io.Out, "\nPostgres cluster %s is being attached to %s\n", clusterID, appName)
	if flag.GetBool(ctx, "hide-connection-string") {
		fmt.Fprintf(io.Out, "The following secret was added to %s:\n  %s\n", appName, variableName)
	} else {
		fmt.Fprintf(io.Out, "The following secret was added to %s:\n  %s=%s\n", appName, variableName, connectionUri)
	}

	return nil
}

// findLimitedUser returns the user called name when the users list limits
// it to some databases, and nil when the list doesn't limit it or doesn't
// have it.
func findLimitedUser(ctx context.Context, clusterID, name string) (*mpgv2.User, error) {
	// Fail closed: without the list, attach can't tell whether the URL
	// would connect.
	users, err := listUsers(ctx, clusterID)
	if err != nil {
		return nil, fmt.Errorf("couldn't check %s's database limits: %w", name, err)
	}
	if i := slices.IndexFunc(users, func(user mpgv2.User) bool { return user.Name == name }); i >= 0 && users[i].DatabasesLimited {
		return &users[i], nil
	}

	return nil, nil
}

// attachDatabaseChoices returns the databases attach offers for user, nil
// for a new user, and whether it also offers to create one. A user limited to
// some databases gets only those, since a new database would be out of its
// reach. Any other user gets every database in the cluster, including one
// whose access comes from SQL grants and so is unknown.
func attachDatabaseChoices(ctx context.Context, flapsClient flapsutil.FlapsClient, legacyClient mpgv2.ClientV2, clusterID string, user *mpgv2.User) ([]string, bool, error) {
	if user != nil && user.DatabasesLimited {
		return slices.Clone(user.Databases), false, nil
	}

	databases, err := listDatabasesPublicFirst(ctx, flapsClient, legacyClient, clusterID)
	if err != nil {
		return nil, false, fmt.Errorf("failed to list databases: %w", err)
	}
	names := make([]string, 0, len(databases))
	for _, database := range databases {
		names = append(names, database.Name)
	}

	return names, true, nil
}

// noDatabasesError is the error for a user limited to no database at all.
func noDatabasesError(user *mpgv2.User) error {
	return fmt.Errorf("user %s can't connect to any database; give it some with fly mpg users set-databases", user.Name)
}

// createUserPublicFirst tries the public Machines API for user creation and
// falls back to the legacy MPGv2 client when useLegacyAPI says so.
func createUserPublicFirst(ctx context.Context, flapsClient flapsutil.FlapsClient, legacyClient mpgv2.ClientV2, clusterID, username, role string, databases []string) (mpgv2.User, error) {
	req := flaps.CreateManagedPostgresUserRequest{
		Username:  username,
		Role:      role,
		Databases: databases,
	}

	// An answer that isn't the waking one may mean the user was created, so
	// the HTTP client must not send the request again on its own.
	created, err := whileWaking(fly.WithoutHTTPRetries(ctx), clusterID, func(ctx context.Context) (flaps.ManagedPostgresUser, error) {
		created, err := flapsClient.CreateManagedPostgresUser(ctx, clusterID, req)

		return created, uiexmpg.PublicCreateUserError(clusterID, err)
	})
	// postgresv2 is only a fallback for users with every database: a server
	// that drops the list there would create an unlimited user.
	if errors.Is(err, flaps.ErrFlapsNotFound) && databases != nil {
		if !flapsutil.IsMissingRoute(err) {
			return mpgv2.User{}, &apiRefusalError{msg: "the cluster was not found, or your token doesn't have access to do this", err: err}
		}

		return mpgv2.User{}, flyerr.WithSuggestion(
			fmt.Errorf("limiting a user to databases isn't available yet: %w", err),
			"Leave out --database to give the user every database, or try again later.",
		)
	}
	if useLegacyAPI(err) {
		response, legacyErr := legacyClient.CreateUserWithRole(ctx, clusterID, mpgv2.CreateUserWithRoleInput{Username: username, Role: role})
		if legacyErr != nil {
			// Without the route, the token isn't the reason.
			if flapsutil.IsMissingRoute(err) {
				return mpgv2.User{}, legacyErr
			}

			return mpgv2.User{}, flyerr.WithSuggestion(legacyErr, writeAccessHint)
		}

		return response.Data, nil
	}
	if err != nil {
		return mpgv2.User{}, err
	}
	// The public API (ui-ex Flaps.ManagedPostgresController.create_user)
	// always sends {"data": {"username", "role"}} on success, so an empty
	// username is an error body sent with a 2xx, which flaps decodes into an
	// empty user. Don't report that as success: attach would fall back to the
	// cluster's default credentials.
	if created.Username == "" {
		return mpgv2.User{}, uiexmpg.NoUserError(clusterID, 0, nil)
	}

	return publicUserToLegacy(created), nil
}

// userCredentials is the internal shape used to carry user credentials through
// the attach flow, compatible with the legacy response fields used elsewhere.
type userCredentials struct {
	User     string
	Password string
}

// getUserCredentialsPublicFirst tries the public Machines API for user
// credentials and falls back to the legacy MPGv2 client on a classified 404.
func getUserCredentialsPublicFirst(ctx context.Context, flapsClient flapsutil.FlapsClient, legacyClient mpgv2.ClientV2, clusterID, username string) (userCredentials, error) {
	creds, err := flapsClient.GetManagedPostgresUserCredentials(ctx, clusterID, username)
	if errors.Is(err, flaps.ErrFlapsNotFound) {
		response, legacyErr := legacyClient.GetUserCredentials(ctx, clusterID, username)
		if legacyErr != nil {
			return userCredentials{}, legacyErr
		}

		return userCredentials{User: response.Data.User, Password: response.Data.Password}, nil
	}
	if err != nil {
		return userCredentials{}, err
	}

	return userCredentials{User: creds.Username, Password: creds.Password}, nil
}

// listDatabasesPublicFirst tries the public Machines API for database listing
// and falls back to the legacy MPGv2 client on a classified 404.
func listDatabasesPublicFirst(ctx context.Context, flapsClient flapsutil.FlapsClient, legacyClient mpgv2.ClientV2, clusterID string) ([]mpgv2.Database, error) {
	databases, err := flapsClient.ListManagedPostgresDatabases(ctx, clusterID)
	if errors.Is(err, flaps.ErrFlapsNotFound) {
		response, legacyErr := legacyClient.ListDatabases(ctx, clusterID)
		if legacyErr != nil {
			return nil, legacyErr
		}

		return response.Data, nil
	}
	if err != nil {
		return nil, err
	}

	dbs := make([]mpgv2.Database, 0, len(databases))
	for _, d := range databases {
		dbs = append(dbs, mpgv2.Database{Name: d.Name})
	}

	return dbs, nil
}

// createDatabasePublicFirst tries the public Machines API for database
// creation and falls back to the legacy MPGv2 client on a classified 404.
func createDatabasePublicFirst(ctx context.Context, flapsClient flapsutil.FlapsClient, legacyClient mpgv2.ClientV2, clusterID, dbName string) error {
	req := flaps.CreateManagedPostgresDatabaseRequest{Name: dbName}

	_, err := flapsClient.CreateManagedPostgresDatabase(ctx, clusterID, req)
	if errors.Is(err, flaps.ErrFlapsNotFound) {
		return legacyClient.CreateDatabase(ctx, clusterID, mpgv2.CreateDatabaseInput{Name: dbName})
	}

	return err
}

// buildConnectionUri parses the base URI and substitutes user, password, and
// database to produce a complete connection string.
func buildConnectionUri(baseUri, user, password, db string) (string, error) {
	parsedURI, err := url.Parse(baseUri)
	if err != nil {
		// The parse error quotes the URI, and with it the cluster's password.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return "", urlErr.Err
		}

		return "", err
	}
	parsedURI.User = url.UserPassword(user, password)
	parsedURI.Path = "/" + db

	return parsedURI.String(), nil
}

// createAttachmentPublicFirst tries the public Machines API for attachment
// creation and falls back to the legacy MPGv2 client on a classified 404.
func createAttachmentPublicFirst(ctx context.Context, flapsClient flapsutil.FlapsClient, legacyClient mpgv2.ClientV2, clusterID string, input mpgv2.CreateAttachmentInput) error {
	req := flaps.CreateManagedPostgresAttachmentRequest{
		AppName: input.AppName,
	}

	_, err := flapsClient.CreateManagedPostgresAttachment(ctx, clusterID, req)
	if errors.Is(err, flaps.ErrFlapsNotFound) {
		_, err := legacyClient.CreateAttachment(ctx, clusterID, input)

		return err
	}
	if err != nil {
		return err
	}

	return nil
}

func secretAlreadySetError(appName, variableName string) error {
	return fmt.Errorf("app %s already has %s set. Use 'fly secrets unset %s' to remove it first", appName, variableName, variableName)
}
