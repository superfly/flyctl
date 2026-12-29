package postgres

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/spf13/cobra"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/flypg"
	"github.com/superfly/flyctl/gql"
	"github.com/superfly/flyctl/helpers"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/appsecrets"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/apps"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/flyutil"
	mach "github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/iostreams"
)

type AttachParams struct {
	DbName       string
	AppName      string
	PgAppName    string
	DbUser       string
	VariableName string
	SuperUser    bool
	Force        bool
}

func newAttach() *cobra.Command {
	const (
		short = "Attach a Fly Postgres cluster to an app"
		long  = `Attach a Fly Postgres cluster to an app. Pass the Postgres app's name as the
argument; the consuming app comes from --app, FLY_APP or fly.toml.

On the cluster, this creates a database and a user, both named after the
consuming app unless --database-name or --database-user say otherwise. Names
are lowercased and hyphens become underscores, including in names you pass.
The user is a superuser unless you pass --superuser=false. The connection
string is then set as a secret on the consuming app (DATABASE_URL unless
--variable-name says otherwise). Use uppercase letters, digits and underscores
for the secret name so detach can find it. Only the name is printed.
The app isn't redeployed; run
` + "`fly secrets deploy`" + ` or ` + "`fly deploy`" + ` to give its running Machines the
secret.

The command fails if the app already has that secret or the user already
exists. If the database already exists, you're asked whether to use it
anyway; pass --yes to skip the question, which is required without a
terminal. Undo it with ` + "`fly postgres detach`" + `.`
		usage = "attach <POSTGRES APP>"
	)

	cmd := command.New(usage, short, long, runAttach,
		command.RequireSession,
		command.RequireAppName,
	)
	cmd.Args = cobra.ExactArgs(1)

	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.String{
			Name:        "database-name",
			Description: "The designated database name for this consuming app.",
		},
		flag.String{
			Name:        "database-user",
			Description: "The database user to create. By default, we will use the name of the consuming app.",
		},
		flag.String{
			Name:        "variable-name",
			Default:     "DATABASE_URL",
			Description: "Secret name on the consuming app (uppercase letters, digits and underscores)",
		},
		flag.Bool{
			Name:        "superuser",
			Default:     true,
			Description: "Grants attached user superuser privileges",
		},
		flag.Yes(),
	)

	return cmd
}

func runAttach(ctx context.Context) error {
	return AttachCluster(ctx, AttachParams{
		AppName:      appconfig.NameFromContext(ctx),
		PgAppName:    flag.FirstArg(ctx),
		DbName:       flag.GetString(ctx, "database-name"),
		DbUser:       flag.GetString(ctx, "database-user"),
		VariableName: flag.GetString(ctx, "variable-name"),
		Force:        flag.GetBool(ctx, "yes"),
		SuperUser:    flag.GetBool(ctx, "superuser"),
	})
}

// AttachCluster is shared by postgres attach and launch.
func AttachCluster(ctx context.Context, params AttachParams) error {
	var (
		flapsClient = flapsutil.ClientFromContext(ctx)

		pgAppName = params.PgAppName
		appName   = params.AppName
	)

	pgApp, err := flapsClient.GetApp(ctx, pgAppName)
	if err != nil {
		return fmt.Errorf("failed retrieving postgres app %s: %w", pgAppName, err)
	}

	if !flapsutil.IsPostgresApp(pgApp) {
		return fmt.Errorf("app %s is not a postgres app", pgAppName)
	}

	// Verify that the target app exists.
	app, err := flapsClient.GetApp(ctx, appName)
	if err != nil {
		return fmt.Errorf("failed retrieving app %s: %w", appName, err)
	}

	if app.Organization.InternalNumericID == 0 || app.Organization.InternalNumericID != pgApp.Organization.InternalNumericID {
		return errors.New("the app and Postgres cluster must be in the same organization")
	}

	params.AppName, params.PgAppName = app.Name, pgApp.Name
	ctx, err = apps.BuildContextForApp(ctx, pgApp)
	if err != nil {
		return err
	}

	flycast, ips, err := flycastAddress(ctx, pgAppName)
	if err != nil {
		return err
	}
	warnIfUnreachable(ctx, pgApp, app, ips)

	return machineAttachCluster(ctx, params, flycast)
}

// warnIfUnreachable prints unreachableWarning, if any, to stderr. It only
// warns: the user may be about to fix the network, and attach still works for
// apps that can reach the cluster some other way.
func warnIfUnreachable(ctx context.Context, pgApp, app *flaps.App, ips []flaps.IPAssignment) {
	if msg := unreachableWarning(pgApp, app, ips); msg != "" {
		io := iostreams.FromContext(ctx)
		fmt.Fprintf(io.ErrOut, "%s %s\n", io.ColorScheme().WarningIcon(), msg)
	}
}

// unreachableWarning explains why app can't reach pgApp's database when they
// are on different private networks, given pgApp's IP assignments, and
// returns "" when app can reach it or reachability can't be told.
func unreachableWarning(pgApp, app *flaps.App, ips []flaps.IPAssignment) string {
	pgNetwork, appNetwork := flapsutil.NetworkName(pgApp), flapsutil.NetworkName(app)
	if pgNetwork == appNetwork {
		return ""
	}

	hasFlycast := false
	for _, ip := range ips {
		if !ip.IsFlycast() {
			continue
		}
		hasFlycast = true

		// Without a network on the assignment, it may be on app's network.
		if ip.Network == nil || flapsutil.NormalizeNetworkName(ip.Network.Name) == appNetwork {
			return ""
		}
	}

	mismatch := fmt.Sprintf("%s is on network %s and %s is on network %s, so %s won't be able to reach the database.",
		app.Name, displayNetwork(appNetwork), pgApp.Name, displayNetwork(pgNetwork), app.Name)

	// Without a Flycast address the connection string uses .internal, which
	// never crosses networks, so a new address wouldn't help.
	if !hasFlycast {
		return mismatch + " Its connection string uses .internal, which only works within one network, so put both apps on the same network."
	}

	// The default network is selected by leaving --network off.
	allocate := fmt.Sprintf("fly ips allocate-v6 --private -a %s", pgApp.Name)
	if appNetwork != "" {
		allocate = fmt.Sprintf("fly ips allocate-v6 --private --network %s -a %s", appNetwork, pgApp.Name)
	}

	return fmt.Sprintf("%s To fix it, give %s a Flycast address on %s's network: %s", mismatch, pgApp.Name, app.Name, allocate)
}

// displayNetwork names a network as users and the CLI flags know it.
func displayNetwork(name string) string {
	if name == "" {
		return flapsutil.DefaultNetwork
	}

	return name
}

// flycastAddress returns the postgres app's Flycast (private IPv6) address, if
// it has one, along with all of its IP assignments.
func flycastAddress(ctx context.Context, pgAppName string) (*string, []flaps.IPAssignment, error) {
	res, err := flapsutil.ClientFromContext(ctx).GetIPAssignments(ctx, pgAppName)
	if err != nil {
		return nil, nil, fmt.Errorf("failed retrieving IP addresses for postgres app %s: %w", pgAppName, err)
	}

	var flycast *string
	for _, ip := range res.IPs {
		if ip.IsFlycast() {
			flycast = &ip.IP
		}
	}

	return flycast, res.IPs, nil
}

func machineAttachCluster(ctx context.Context, params AttachParams, flycast *string) error {
	// Minimum image version requirements
	var (
		MinPostgresHaVersion         = "0.0.19"
		MinPostgresStandaloneVersion = "0.0.7"
		MinPostgresFlexVersion       = "0.0.3"
	)

	machines, err := mach.ListActive(ctx, params.PgAppName)
	if err != nil {
		return fmt.Errorf("machines could not be retrieved %w", err)
	}

	if len(machines) == 0 {
		return flyerr.WithSuggestion(errors.New("no active machines found"),
			fmt.Sprintf("Check `fly machines list -a %s`. If a failed launch left an empty app, use a different name when creating the Postgres cluster.", params.PgAppName))
	}

	if err := hasRequiredVersionOnMachines(params.PgAppName, machines, MinPostgresHaVersion, MinPostgresFlexVersion, MinPostgresStandaloneVersion); err != nil {
		return err
	}

	leader, err := pickLeader(ctx, machines)
	if err != nil {
		return err
	}

	return runAttachCluster(ctx, leader.PrivateIP, params, flycast)
}

// Registration converts names to upper snake case. The secrets API uses
// the exact name, and detach later unsets the registered name.
var attachSecretName = regexp.MustCompile(`^[A-Z0-9_]+$`)

func runAttachCluster(ctx context.Context, leaderIP string, params AttachParams, flycast *string) (retErr error) {
	var (
		client = flyutil.ClientFromContext(ctx)
		dialer = agent.DialerFromContext(ctx)
		io     = iostreams.FromContext(ctx)

		appName   = params.AppName
		pgAppName = params.PgAppName
		dbName    = params.DbName
		dbUser    = params.DbUser
		varName   = params.VariableName
		force     = params.Force
		superuser = params.SuperUser
	)

	flapsClient := flapsutil.ClientFromContext(ctx)

	if dbName == "" {
		dbName = appName
	}

	if dbUser == "" {
		dbUser = appName
	}

	dbUser = strings.ToLower(strings.ReplaceAll(dbUser, "-", "_"))

	if varName == "" {
		varName = "DATABASE_URL"
	}

	if !attachSecretName.MatchString(varName) {
		return fmt.Errorf("invalid --variable-name %q. Use uppercase letters, digits and underscores so detach can find the same secret", varName)
	}

	dbName = strings.ToLower(strings.ReplaceAll(dbName, "-", "_"))

	pgclient := flypg.NewFromInstance(leaderIP, dialer)

	fmt.Fprintln(io.Out, "Checking for existing attachments")

	secrets, err := appsecrets.List(ctx, flapsClient, appName)
	if err != nil {
		return err
	}
	for _, secret := range secrets {
		if secret.Name == varName {
			return fmt.Errorf("consumer app %q already contains a secret named %s", appName, varName)
		}
	}

	// Check to see if database exists
	dbExists, err := pgclient.DatabaseExists(ctx, dbName)
	if err != nil {
		return err
	}
	if dbExists && !force {
		msg := fmt.Sprintf("Database %q already exists. Continue with the attachment process?", dbName)
		switch confirm, err := prompt.Confirm(ctx, msg); {
		case err == nil:
			if !confirm {
				return nil
			}
		case prompt.IsNonInteractive(err):
			return prompt.NonInteractiveError(fmt.Sprintf("database %q already exists; pass --yes to attach to it when not running interactively", dbName))
		default:
			return err
		}
	}

	// Check to see if user exists
	usrExists, err := pgclient.UserExists(ctx, dbUser)
	if err != nil {
		return err
	}
	if usrExists {
		return fmt.Errorf("database user %q already exists. Please specify a new database user via --database-user", dbUser)
	}

	// A previous failed attach can have left metadata that detach still uses.
	attachments, err := client.ListPostgresClusterAttachments(ctx, appName, pgAppName)
	if err != nil {
		return fmt.Errorf("checking existing attachments: %w", err)
	}
	for _, a := range attachments {
		if a == nil {
			return errors.New("could not read an existing Postgres attachment")
		}
		if a.DatabaseUser == dbUser || a.EnvironmentVariableName == varName {
			return fmt.Errorf("existing attachment to %s already uses database user %q or secret %q. Choose an unused --database-user and --variable-name", pgAppName, dbUser, varName)
		}
	}

	// Run the same checks as registration before creating anything. An older
	// server or a missing confirmation must stop the attach here.
	check, err := gql.ValidatePostgresAttach(fly.WithoutHTTPRetries(ctx), client.GenqClient(), appName, pgAppName)
	if err != nil {
		return fmt.Errorf("checking whether Postgres attach is allowed: %w", err)
	}
	if !check.AttachPostgresCluster.DryRun {
		return errors.New("the API did not confirm the Postgres attach check")
	}

	pwd, err := helpers.RandString(15)
	if err != nil {
		return err
	}

	// The CLI exits silently on Ctrl+C. Once writes begin, show the
	// recovery advice even on cancellation without changing the exit code.
	defer func() {
		if errors.Is(retErr, context.Canceled) {
			fmt.Fprintln(io.ErrOut, retErr)
		}
	}()

	// Create database if it doesn't already exist
	if !dbExists {
		fmt.Fprintln(io.Out, "Creating database")

		if err := pgclient.CreateDatabase(ctx, dbName); err != nil {
			return fmt.Errorf("creating database %q: %w. If it was created, retry with --yes to reuse it", dbName, err)
		}
	}

	fmt.Fprintln(io.Out, "Creating user")

	if err := pgclient.CreateUser(ctx, dbUser, pwd, superuser); err != nil {
		// A duplicate or lost reply does not prove that this call owns the user.
		if strings.Contains(err.Error(), pwd) {
			err = errors.New("cluster error")
		}

		return fmt.Errorf("creating user %q on %s: %w. Check `fly postgres users list -a %s`. "+
			"If the user exists, choose a new --database-user. Use --yes to reuse database %q", dbUser, pgAppName, err, pgAppName, dbName)
	}

	connectionString := fmt.Sprintf(
		"postgres://%s:%s@top2.nearest.of.%s.internal:5432/%s?sslmode=disable",
		dbUser, pwd, pgAppName, dbName,
	)
	if flycast != nil {
		connectionString = fmt.Sprintf(
			"postgres://%s:%s@%s.flycast:5432/%s?sslmode=disable",
			dbUser, pwd, pgAppName, dbName,
		)
	}
	version, err := createAttachSecret(ctx, flapsClient, appName, varName, connectionString)
	if err != nil {
		return fmt.Errorf("creating secret %s on %s: %w. Created user %q on %s for database %q. "+
			"Check `fly secrets list -a %s` before retrying with --yes, a new --database-user and an unused --variable-name", varName, appName, err, dbUser, pgAppName, dbName, appName)
	}
	if version == 0 || appsecrets.SetMinvers(ctx, appName, version) != nil {
		fmt.Fprintf(io.ErrOut, "Warning: %s was set but its version could not be saved. Run `fly secrets sync -a %s` before deploying.\n", varName, appName)
	}

	// Registration converts the key to upper snake case. Give it lowercase
	// input so it won't insert new word breaks (e.g. DB2URL -> DB2_URL).
	input := fly.AttachPostgresClusterInput{
		AppID:                appName,
		PostgresClusterAppID: pgAppName,
		ManualEntry:          true,
		DatabaseName:         new(dbName),
		DatabaseUser:         new(dbUser),
		VariableName:         new(strings.ToLower(varName)),
	}

	// Detach needs the user and secret. A lost reply may mean registration
	// succeeded, so never remove either by name or replay the mutation.
	fmt.Fprintln(io.Out, "Registering attachment")
	result, err := client.AttachPostgresCluster(fly.WithoutHTTPRetries(ctx), input)
	if err == nil && result == nil {
		err = errors.New("empty registration response")
	}
	if err != nil {
		return fmt.Errorf("could not confirm attachment of %s to %s: %w. "+
			"Kept database %q, user %q and secret %s. Check whether the attachment exists before retrying "+
			"with --yes, a new --database-user and an unused --variable-name", pgAppName, appName, err, dbName, dbUser, varName)
	}

	if result.EnvironmentVariableName != varName {
		return fmt.Errorf("the attachment registered a different secret name than %s. Check the attachment and secrets on %s before detaching or retrying", varName, appName)
	}

	fmt.Fprintf(io.Out, "\nPostgres cluster %s is now attached to %s\n", pgAppName, appName)
	fmt.Fprintf(io.Out, "Secret %s was added to %s\n", varName, appName)

	return nil
}

// appsecrets.Create can fall back to an overwriting update on older servers.
// Only register after a confirmed create. The response body can echo the URL.
func createAttachSecret(ctx context.Context, client flapsutil.FlapsClient, app, name, value string) (uint64, error) {
	secret, status, err := flapsutil.CreateAppSecretWithStatus(ctx, client, app, name, value)
	if flapsutil.IsMissingRoute(err) {
		return 0, fmt.Errorf("create-only secrets are unavailable (HTTP %d). Wait for API support before retrying", status)
	}

	switch status {
	case http.StatusCreated:
		if err != nil {
			// The write succeeded but the version could not be read.
			return 0, nil
		}
		return secret.Version, nil
	case http.StatusConflict:
		return 0, appsecrets.ErrSecretExists
	case 0:
		return 0, err
	default:
		return 0, fmt.Errorf("secret creation returned HTTP %d", status)
	}
}
