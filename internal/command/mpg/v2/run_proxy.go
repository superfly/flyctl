package cmdv2

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mpgutil"
	"github.com/superfly/flyctl/internal/uiex/mpg"
	mpgv2 "github.com/superfly/flyctl/internal/uiex/mpg/v2"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/proxy"
)

func RunProxy(ctx context.Context, clusterID string, resolvedOrgSlug string, proxyPort string) error {
	_, params, err := GetMpgProxyParams(ctx, proxyPort, clusterID, resolvedOrgSlug)
	if err != nil {
		return err
	}

	return proxy.Connect(ctx, params)
}

// GetMpgProxyParams builds proxy connection parameters for a given cluster
// without requiring database credentials.
// resolvedOrgSlug should already be the aliased slug suitable for wireguard tunnels.
func GetMpgProxyParams(
	ctx context.Context,
	localProxyPort string,
	clusterID string,
	resolvedOrgSlug string,
) (*mpgv2.ManagedCluster, *proxy.ConnectParams, error) {
	response, _, port, err := getCluster(ctx, clusterID)
	if err != nil {
		return nil, nil, err
	}

	cluster, params, err := buildProxyParams(ctx, response, port, localProxyPort, resolvedOrgSlug)
	if err != nil {
		return nil, nil, err
	}

	return cluster, params, nil
}

// GetMpgConnectParams resolves credentials and proxy parameters.
func GetMpgConnectParams(
	ctx context.Context,
	localProxyPort string,
	username string,
	clusterID string,
	resolvedOrgSlug string,
) (*mpgv2.ManagedCluster, *proxy.ConnectParams, *mpgv2.GetClusterCredentialsResponse, error) {
	response, useLegacy, port, err := getCluster(ctx, clusterID)
	if err != nil {
		return nil, nil, nil, err
	}

	credentials, err := resolveConnectCredentials(ctx, response, useLegacy, username)
	if err != nil {
		return nil, nil, nil, err
	}

	cluster, params, err := buildProxyParams(ctx, response, port, localProxyPort, resolvedOrgSlug)
	if err != nil {
		return nil, nil, nil, err
	}

	return cluster, params, credentials, nil
}

// getCluster tries the public API, falling back to the legacy client only
// when the flaps route is missing.
// It returns the credential source and direct endpoint port (5432 for legacy).
func getCluster(ctx context.Context, clusterID string) (*mpgv2.GetClusterResponse, bool, int, error) {
	flapsClient := flapsutil.ClientFromContext(ctx)
	publicCluster, err := flapsClient.GetManagedPostgresCluster(ctx, clusterID)
	if err == nil {
		response, port := publicToLegacyClusterResponse(publicCluster)

		return &response, false, port, nil
	}

	if !flapsutil.IsFlapsRouteMissing(err) {
		return nil, false, 0, fmt.Errorf("failed retrieving cluster %s: %w", clusterID, err)
	}

	legacyClient := mpgv2.ClientFromContext(ctx)
	response, err := legacyClient.GetClusterById(ctx, clusterID)
	if err != nil {
		return nil, true, 0, fmt.Errorf("failed retrieving cluster %s: %w", clusterID, err)
	}

	return &response, true, mpgutil.DefaultPort, nil
}

// publicToLegacyClusterResponse adapts the public cluster to the legacy shape.
// The advertised direct port is returned unchanged for validation.
func publicToLegacyClusterResponse(c flaps.ManagedPostgresCluster) (mpgv2.GetClusterResponse, int) {
	port := c.Endpoints.Primary.Direct.Port

	return mpgv2.GetClusterResponse{
		Data: mpgv2.ManagedCluster{
			Id:            c.ID,
			Name:          c.Name,
			Status:        c.Status,
			Region:        c.Region,
			Plan:          c.Plan,
			Disk:          c.DiskSizeGB,
			Replicas:      c.Replicas,
			Organization:  fly.Organization{Name: c.Organization.Name, Slug: c.Organization.Slug},
			IpAssignments: mpg.ManagedClusterIpAssignments{Direct: c.Endpoints.Primary.Direct.Host},
		},
	}, port
}

// resolveConnectCredentials reads credentials from the API that found the cluster, and public defaults from the v2 show, as attach does.
func resolveConnectCredentials(
	ctx context.Context,
	response *mpgv2.GetClusterResponse,
	useLegacy bool,
	username string,
) (*mpgv2.GetClusterCredentialsResponse, error) {
	var credentials mpgv2.GetClusterCredentialsResponse

	// A paused cluster has no credentials to read. The legacy show said so;
	// wait for the cluster to wake and read them again. The public path
	// waits in publicConnectDefaults.
	if status := response.Credentials.Status; useLegacy &&
		(status == mpgv2.CredentialsStatusWaking || status == mpgv2.CredentialsStatusPaused) {
		awake, err := mpgv2.GetAwakeClusterById(ctx, mpgv2.ClientFromContext(ctx), response.Data.Id, wakeNotice{ctx})
		if err != nil {
			return nil, fmt.Errorf("failed retrieving cluster %s: %w", response.Data.Id, err)
		}
		response.Credentials = awake.Credentials
	}

	switch {
	case username != "" && useLegacy:
		mpgClient := mpgv2.ClientFromContext(ctx)
		userCreds, err := mpgClient.GetUserCredentials(ctx, response.Data.Id, username)
		if err != nil {
			return nil, fmt.Errorf("failed retrieving credentials for user %s: %w", username, err)
		}

		credentials = mpgv2.GetClusterCredentialsResponse{
			User:     userCreds.Data.User,
			Password: userCreds.Data.Password,
			DBName:   response.Credentials.DBName,
		}
	case username != "":
		_, database, err := publicConnectDefaults(ctx, response.Data.Id)
		if err != nil {
			return nil, err
		}

		flapsClient := flapsutil.ClientFromContext(ctx)
		userCreds, err := flapsClient.GetManagedPostgresUserCredentials(ctx, response.Data.Id, username)
		if err != nil {
			return nil, fmt.Errorf("failed retrieving credentials for user %s: %w", username, err)
		}

		credentials = mpgv2.GetClusterCredentialsResponse{
			User:     userCreds.Username,
			Password: userCreds.Password,
			DBName:   database,
		}
	case useLegacy:
		credentials = response.Credentials
	default:
		user, database, err := publicConnectDefaults(ctx, response.Data.Id)
		if err != nil {
			return nil, err
		}

		flapsClient := flapsutil.ClientFromContext(ctx)
		userCreds, err := flapsClient.GetManagedPostgresUserCredentials(ctx, response.Data.Id, user)
		if err != nil {
			// Not a legacy fallback: any 404 here, including ui-ex's JSON
			// "User not found", means the default user hasn't been created yet.
			if errors.Is(err, flaps.ErrFlapsNotFound) {
				return nil, fmt.Errorf("cluster is still initializing, wait a bit more")
			}

			return nil, fmt.Errorf("failed retrieving credentials for user %s: %w", user, err)
		}

		credentials = mpgv2.GetClusterCredentialsResponse{
			User:     userCreds.Username,
			Password: userCreds.Password,
			DBName:   database,
		}
	}

	if useLegacy {
		// Only legacy default-user credentials include a status.
		if username == "" {
			if credentials.Status == "initializing" {
				return nil, fmt.Errorf("cluster is still initializing, wait a bit more")
			}

			if credentials.Status == "error" || credentials.Password == "" {
				return nil, fmt.Errorf("error getting cluster password")
			}
		} else if credentials.Password == "" {
			return nil, fmt.Errorf("error getting user password")
		}
	} else if credentials.Password == "" {
		if username == "" {
			return nil, fmt.Errorf("error getting cluster password")
		}

		return nil, fmt.Errorf("error getting user password")
	}

	return &credentials, nil
}

// wakeNotice writes the notice of a wait for a waking cluster to the
// context's output. It looks the output up when the notice is written, as
// the lookups here needed no IOStreams before they could wait.
type wakeNotice struct{ ctx context.Context }

func (w wakeNotice) Write(p []byte) (int, error) {
	return iostreams.FromContext(w.ctx).Out.Write(p)
}

// publicConnectDefaults asks the v2 show, since some clusters migrated from v1 keep a pgdb-<hashid> main user.
// A paused cluster's show names no user, so it waits for one that is waking.
func publicConnectDefaults(ctx context.Context, clusterID string) (string, string, error) {
	response, err := mpgv2.GetAwakeClusterById(ctx, mpgv2.ClientFromContext(ctx), clusterID, wakeNotice{ctx})
	if err != nil {
		return "", "", fmt.Errorf("failed retrieving default user for cluster %s: %w", clusterID, err)
	}

	user := cmp.Or(response.Credentials.User, mpgutil.DefaultUsername)
	database := cmp.Or(response.Credentials.DBName, mpgutil.DefaultDatabase)

	return user, database, nil
}

func buildProxyParams(
	ctx context.Context,
	response *mpgv2.GetClusterResponse,
	port int,
	localProxyPort string,
	resolvedOrgSlug string,
) (*mpgv2.ManagedCluster, *proxy.ConnectParams, error) {
	cluster, params, err := proxyParams(response, port, localProxyPort, resolvedOrgSlug, flag.GetBindAddr(ctx), nil)
	if err != nil {
		return nil, nil, err
	}

	client := flyutil.ClientFromContext(ctx)

	// Establish wireguard tunnel after validating all prerequisites.
	agentclient, err := agent.Establish(ctx, client)
	if err != nil {
		return nil, nil, err
	}

	dialer, err := agentclient.ConnectToTunnel(ctx, resolvedOrgSlug, "", false)
	if err != nil {
		return nil, nil, err
	}

	params.Dialer = dialer

	return cluster, params, nil
}

func proxyParams(
	response *mpgv2.GetClusterResponse,
	port int,
	localProxyPort string,
	resolvedOrgSlug string,
	bindAddr string,
	dialer agent.Dialer,
) (*mpgv2.ManagedCluster, *proxy.ConnectParams, error) {
	cluster := &response.Data
	if cluster.IpAssignments.Direct == "" {
		return nil, nil, fmt.Errorf("error getting cluster IP")
	}

	if port < 1 || port > 65535 {
		return nil, nil, fmt.Errorf("invalid cluster port %d: must be between 1 and 65535", port)
	}

	return cluster, &proxy.ConnectParams{
		Ports:            []string{localProxyPort, strconv.Itoa(port)},
		OrganizationSlug: resolvedOrgSlug,
		Dialer:           dialer,
		BindAddr:         bindAddr,
		RemoteHost:       cluster.IpAssignments.Direct,
	}, nil
}
