package cmdv2

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/url"
	"slices"
	"strings"

	"github.com/logrusorgru/aurora"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/mpgutil"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/tracing"
	mpgv2 "github.com/superfly/flyctl/internal/uiex/mpg/v2"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/proxy"
)

func RunConnect(ctx context.Context, clusterID string, resolvedOrgSlug string, proxyPort string, psqlPath string) (err error) {
	io := iostreams.FromContext(ctx)
	options := mpgutil.PsqlOptionsFromContext(ctx)

	localProxyPort := proxyPort

	// Username selection: flag > prompt (if interactive) > empty (use default credentials)
	username := flag.GetString(ctx, "username")
	// limited is set when the user is limited to some databases.
	var limited *mpgv2.User
	if username == "" && io.IsInteractive() && !options.Scripted() {
		// Prompt for user selection
		users, err := listUsers(ctx, clusterID)
		if err != nil {
			return fmt.Errorf("failed to list users: %w", err)
		}

		if len(users) > 0 {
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
			if users[userIndex].DatabasesLimited {
				limited = &users[userIndex]
			}
		}
		// If no users found, username remains empty and will use default credentials
	} else if username != "" && flag.GetString(ctx, "database") == "" {
		limited = connectLimitedUser(ctx, clusterID, username)
	}

	// Database selection priority: flag > prompt result (if interactive) > credentials.DBName
	var db string
	if database := flag.GetString(ctx, "database"); database != "" {
		db = database
	} else if io.IsInteractive() && !options.Scripted() {
		// Prompt for database selection
		var dbOptions []string
		if limited != nil {
			// A limited user is offered only what it can reach.
			if len(limited.Databases) == 0 {
				return noDatabasesError(limited)
			}
			dbOptions = limited.Databases
		} else {
			mpgClient := mpgv2.ClientFromContext(ctx)
			databasesResponse, err := mpgClient.ListDatabases(ctx, clusterID)
			if err != nil {
				return fmt.Errorf("failed to list databases: %w", err)
			}
			for _, database := range databasesResponse.Data {
				dbOptions = append(dbOptions, database.Name)
			}
		}

		if len(dbOptions) > 0 {
			var dbIndex int
			err = prompt.Select(ctx, &dbIndex, "Select database:", "", dbOptions...)
			if err != nil {
				return err
			}

			db = dbOptions[dbIndex]
		}
	}

	lookupCtx, finishLookup := tracing.StartWorkflowPhase(ctx, "lookup_credentials")
	cluster, params, credentials, err := GetMpgConnectParams(lookupCtx, localProxyPort, username, clusterID, resolvedOrgSlug)
	finishLookup(err)
	if err != nil {
		return err
	}

	maybeWarnNotReady(io.ErrOut, cluster)

	if db == "" {
		// The cluster's default user can be limited too.
		if username == "" {
			limited = connectLimitedUser(ctx, clusterID, credentials.User)
		}
		if limited != nil {
			if db, err = limitedConnectDatabase(limited, credentials.DBName); err != nil {
				return err
			}
		}
	}

	// We want to handle cancels ourselves, since they can pass through
	// as query cancellations to psql without killing the proxy.
	proxyCtx, proxyCancel := context.WithCancelCause(context.WithoutCancel(mpgutil.PsqlProxyContext(ctx, options)))
	defer proxyCancel(fmt.Errorf("Postgres proxy stopped: %w", context.Canceled))

	var listenAddr net.Addr
	err = tracing.WorkflowPhase(proxyCtx, "start_proxy", func(ctx context.Context) (err error) {
		listenAddr, err = proxy.StartListenerOrFree(ctx, params)

		return err
	})
	if err != nil {
		return err
	}

	// The proxy may have picked a free port; connect to the one it got.
	listenPort, err := mpgutil.ListenPort(listenAddr)
	if err != nil {
		return err
	}

	connectUrl := buildConnectURL(credentials, db, listenPort)

	return mpgutil.RunPsql(ctx, psqlPath, connectUrl, options)
}

// connectLimitedUser returns the user called name when it is limited to some
// databases, and nil otherwise. Connect goes on without the limits when the
// users can't be listed: Postgres then refuses a database the user can't
// reach, as it did before.
func connectLimitedUser(ctx context.Context, clusterID, name string) *mpgv2.User {
	user, err := findLimitedUser(ctx, clusterID, name)
	if err != nil {
		return nil
	}

	return user
}

// limitedConnectDatabase picks the database for a limited user when none was
// asked for: the cluster's default if the user can reach it, else the user's
// only database.
func limitedConnectDatabase(user *mpgv2.User, clusterDefault string) (string, error) {
	switch {
	case len(user.Databases) == 0:
		return "", noDatabasesError(user)
	case slices.Contains(user.Databases, clusterDefault):
		return clusterDefault, nil
	case len(user.Databases) == 1:
		return user.Databases[0], nil
	default:
		return "", fmt.Errorf("user %s can connect only to some databases; pass --database with one of: %s", user.Name, strings.Join(user.Databases, ", "))
	}
}

// buildConnectURL prefers the selected database over the credential default.
func buildConnectURL(credentials *mpgv2.GetClusterCredentialsResponse, db string, localProxyPort string) string {
	if db == "" {
		db = credentials.DBName
	}

	// Escape the user, password and database name: psql and the built-in
	// client both decode them, and a '#', '/', '?' or '%' would otherwise
	// change how the URL parses.
	u := url.URL{
		Scheme: "postgresql",
		User:   url.UserPassword(credentials.User, credentials.Password),
		Host:   net.JoinHostPort("localhost", localProxyPort),
		Path:   "/" + db,
	}

	return u.String()
}

// maybeWarnNotReady warns when a cluster is not in ready state.
func maybeWarnNotReady(errOut io.Writer, cluster *mpgv2.ManagedCluster) {
	if cluster == nil || cluster.Status == "ready" {
		return
	}

	fmt.Fprintf(errOut, "%s Cluster is not in ready state, currently: %s\n", aurora.Yellow("WARN"), cluster.Status)
}
