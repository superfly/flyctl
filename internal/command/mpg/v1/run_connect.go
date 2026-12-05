package cmdv1

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/url"

	"github.com/logrusorgru/aurora"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/mpgutil"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/tracing"
	mpgv1 "github.com/superfly/flyctl/internal/uiex/mpg/v1"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/proxy"
)

func RunConnect(ctx context.Context, clusterID string, resolvedOrgSlug string, proxyPort string, psqlPath string) (err error) {
	io := iostreams.FromContext(ctx)
	options := mpgutil.PsqlOptionsFromContext(ctx)

	localProxyPort := proxyPort

	// Username selection: flag > prompt (if interactive) > empty (use default credentials)
	username := flag.GetString(ctx, "username")
	if username == "" && io.IsInteractive() && !options.Scripted() {
		// Prompt for user selection
		mpgClient := mpgv1.ClientFromContext(ctx)
		usersResponse, err := mpgClient.ListUsers(ctx, clusterID)
		if err != nil {
			return fmt.Errorf("failed to list users: %w", err)
		}

		if len(usersResponse.Data) > 0 {
			var userOptions []string
			for _, user := range usersResponse.Data {
				userOptions = append(userOptions, fmt.Sprintf("%s [%s]", user.Name, user.Role))
			}

			var userIndex int
			err = prompt.Select(ctx, &userIndex, "Select user:", "", userOptions...)
			if err != nil {
				return err
			}

			username = usersResponse.Data[userIndex].Name
		}
		// If no users found, username remains empty and will use default credentials
	}

	// Database selection priority: flag > prompt result (if interactive) > credentials.DBName
	var db string
	if database := flag.GetString(ctx, "database"); database != "" {
		db = database
	} else if io.IsInteractive() && !options.Scripted() {
		// Prompt for database selection
		mpgClient := mpgv1.ClientFromContext(ctx)
		databasesResponse, err := mpgClient.ListDatabases(ctx, clusterID)
		if err != nil {
			return fmt.Errorf("failed to list databases: %w", err)
		}

		if len(databasesResponse.Data) > 0 {
			var dbOptions []string
			for _, database := range databasesResponse.Data {
				dbOptions = append(dbOptions, database.Name)
			}

			var dbIndex int
			err = prompt.Select(ctx, &dbIndex, "Select database:", "", dbOptions...)
			if err != nil {
				return err
			}

			db = databasesResponse.Data[dbIndex].Name
		}
	}

	lookupCtx, finishLookup := tracing.StartWorkflowPhase(ctx, "lookup_credentials")
	cluster, params, credentials, err := GetMpgConnectParams(lookupCtx, localProxyPort, username, clusterID, resolvedOrgSlug)
	finishLookup(err)
	if err != nil {
		return err
	}

	// Only this command's psql or built-in client uses the proxy, so keep
	// it off other hosts. connect has no --bind-addr flag, and an empty
	// address would listen on every interface.
	params.BindAddr = proxy.LoopbackAddr

	maybeWarnNotReady(io.ErrOut, cluster)

	// We want to handle cancels ourselves, since they can pass through
	// as query cancellations to psql without killing the proxy.
	proxyCtx, proxyCancel := context.WithCancelCause(context.WithoutCancel(mpgutil.PsqlProxyContext(ctx, options)))
	defer proxyCancel(fmt.Errorf("Postgres proxy stopped: %w", context.Canceled))

	var listenAddr net.Addr
	err = tracing.WorkflowPhase(proxyCtx, "start_proxy", func(ctx context.Context) (err error) {
		listenAddr, err = proxy.StartListener(ctx, params)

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

// buildConnectURL prefers the selected database over the credential default.
func buildConnectURL(credentials *mpgv1.GetManagedClusterCredentialsResponse, db string, localProxyPort string) string {
	if db == "" {
		db = credentials.DBName
	}

	// The proxy listens on proxy.LoopbackAddr (127.0.0.1) only. "localhost"
	// can resolve to ::1 first, where another process could hold the same
	// port and receive these credentials.
	//
	// Escape the user, password and database name: psql and the built-in
	// client both decode them, and a '#', '/', '?' or '%' would otherwise
	// change how the URL parses.
	u := url.URL{
		Scheme: "postgresql",
		User:   url.UserPassword(credentials.User, credentials.Password),
		Host:   net.JoinHostPort(proxy.LoopbackAddr, localProxyPort),
		Path:   "/" + db,
	}

	return u.String()
}

// maybeWarnNotReady warns when a cluster is not in ready state.
func maybeWarnNotReady(errOut io.Writer, cluster *mpgv1.ManagedCluster) {
	if cluster == nil || cluster.Status == "ready" {
		return
	}

	fmt.Fprintf(errOut, "%s Cluster is not in ready state, currently: %s\n", aurora.Yellow("WARN"), cluster.Status)
}
