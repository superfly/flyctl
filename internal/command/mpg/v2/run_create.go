package cmdv2

import (
	"context"
	"fmt"
	"github.com/superfly/flyctl/internal/tracing"
	stdio "io"
	"net/url"
	"strconv"
	"time"

	"github.com/samber/lo"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mpgutil"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/requestauth"
	"github.com/superfly/flyctl/iostreams"
)

type CreateClusterParams struct {
	Name           string
	OrgSlug        string
	OrgID          uint64
	Plan           string
	StorageInGb    int
	PGMajorVersion int
	PostGISEnabled bool

	// JSONOutput sends progress to stderr and prints a createResult as
	// JSON on stdout once the cluster is ready.
	JSONOutput bool
}

// createResult is what --json prints. ConnectionString reaches the cluster
// only over the organization's private network; ProxyConnectionString works
// from this machine while ProxyCommand runs.
type createResult struct {
	ID                    string `json:"id"`
	Name                  string `json:"name"`
	Organization          string `json:"organization"`
	Region                string `json:"region"`
	Plan                  string `json:"plan"`
	VolumeSizeGB          int    `json:"volume_size_gb"`
	PostGIS               bool   `json:"postgis"`
	ConnectionString      string `json:"connection_string"`
	ProxyCommand          string `json:"proxy_command"`
	ProxyConnectionString string `json:"proxy_connection_string"`
	DashboardURL          string `json:"dashboard_url"`
}

type CreatePlanDisplay struct {
	Name       string
	CPU        string
	Memory     string
	PricePerMo int
}

// flyUser and flyDB are the fixed credentials used by the public
// Machines API's create/credentials response. The public credentials
// endpoint carries no database name, so the connection URI is composed
// against the literal "fly-db" database.
const (
	flyUser = "fly-user"
	flyDB   = "fly-db"
)

// RunCreate provisions a new Managed Postgres cluster via the public
// Machines API (flaps) and prints the connection string once ready.
//
// Unlike the other migrated MPG commands, this one deliberately does NOT
// fall back to the private client on a failed or ambiguous create call:
// retrying a mutating create against a different backend risks
// double-provisioning a cluster. Errors from CreateManagedPostgresCluster
// are propagated to the caller as-is.
//
// orgRawSlug is accepted for API parity with the previous implementation;
// region discovery is now driven by the non-org-scoped Machines API region
// list (mpgutil.AllRegions, filtered with mpgutil.OpenRegions for the
// picker and error messages).
func RunCreate(ctx context.Context, orgRawSlug string, params *CreateClusterParams, planDisplay *CreatePlanDisplay) error {
	_ = orgRawSlug

	io := iostreams.FromContext(ctx)
	flapsClient := flapsutil.ClientFromContext(ctx)

	// Get MPG regions from the public Machines API region list. Deprecated
	// (closing) regions are never offered, but an explicit --region naming one
	// goes to the server, which still lets organizations already there in.
	allMPGRegions, err := mpgutil.AllRegions(ctx)
	if err != nil {
		return err
	}

	mpgRegions := mpgutil.OpenRegions(allMPGRegions)
	availableCodes := lo.Map(mpgRegions, func(r fly.Region, _ int) string { return r.Code })

	// Check if region was specified via flag
	regionCode := flag.GetString(ctx, "region")
	var selectedRegionCode string

	// An explicit MPG region, deprecated ones included, is left to the server.
	if regionCode != "" && lo.ContainsBy(allMPGRegions, func(r fly.Region) bool { return r.Code == regionCode }) {
		selectedRegionCode = regionCode
	} else {
		if len(mpgRegions) == 0 {
			return fmt.Errorf("no valid regions found for Managed Postgres")
		}

		if regionCode != "" {
			return fmt.Errorf("region %s is not available for Managed Postgres. Available regions: %v (fly platform regions shows them in its MPG column)", regionCode, availableCodes)
		}

		// Create region options for prompt
		var regionOptions []string
		for _, region := range mpgRegions {
			regionOptions = append(regionOptions, fmt.Sprintf("%s (%s)", region.Name, region.Code))
		}

		var selectedIndex int
		if err := prompt.Select(ctx, &selectedIndex, "Select a region for your Managed Postgres cluster", "", regionOptions...); err != nil {
			if prompt.IsNonInteractive(err) {
				return prompt.NonInteractiveError(fmt.Sprintf("region must be specified with --region when not running interactively. Available regions: %v (fly platform regions shows them in its MPG column)", availableCodes))
			}

			return err
		}

		selectedRegionCode = mpgRegions[selectedIndex].Code
	}

	createReq := flaps.CreateManagedPostgresClusterRequest{
		Name:           params.Name,
		Region:         selectedRegionCode,
		Plan:           params.Plan,
		OrgSlug:        params.OrgSlug,
		DiskSizeGB:     params.StorageInGb,
		PGMajorVersion: strconv.Itoa(params.PGMajorVersion),
		PostGISEnabled: params.PostGISEnabled,
	}

	ctx = requestauth.WithOrganizations(ctx, params.OrgID)
	cluster, err := tracing.WorkflowStep(ctx, "request_cluster", func(ctx context.Context) (flaps.ManagedPostgresCluster, error) {
		return flapsClient.CreateManagedPostgresCluster(ctx, createReq)
	})
	if err != nil {
		return fmt.Errorf("failed creating managed postgres cluster: %w", err)
	}

	clusterID := cluster.ID

	var connectionURI, password string

	// With --json, stdout carries only the result, so progress goes to stderr.
	out := io.Out
	if params.JSONOutput {
		out = io.ErrOut
	}
	dashboardURL := fmt.Sprintf("https://fly.io/dashboard/%s/managed_postgres/%s", params.OrgSlug, clusterID)

	// Output plan details after creation
	fmt.Fprintf(out, "Selected Plan: %s\n", planDisplay.Name)
	fmt.Fprintf(out, "  CPU: %s\n", planDisplay.CPU)
	fmt.Fprintf(out, "  Memory: %s\n", planDisplay.Memory)
	fmt.Fprintf(out, "  Price: $%d per month\n\n", planDisplay.PricePerMo)

	// Wait for cluster to be ready
	fmt.Fprintf(out, "Waiting for cluster %s (%s) to be ready...\n", params.Name, clusterID)
	fmt.Fprintf(out, "You can view the cluster in the UI at: %s\n", dashboardURL)
	fmt.Fprintf(out, "You can cancel this wait with Ctrl+C - the cluster will continue provisioning in the background.\n")
	fmt.Fprintf(out, "Once ready, you can connect to the database with: fly mpg connect %s\n\n", clusterID)
	if err := tracing.WorkflowPhase(ctx, "wait_for_ready", func(ctx context.Context) error {
		for {
			res, err := flapsClient.GetManagedPostgresCluster(ctx, clusterID)
			if err != nil {
				return fmt.Errorf("failed checking cluster status: %w", err)
			}

			if res.ID == "" {
				return fmt.Errorf("invalid cluster response: no cluster ID")
			}

			switch res.Status {
			case flaps.ManagedPostgresStatusReady:
				creds, credErr := flapsClient.GetManagedPostgresUserCredentials(ctx, clusterID, flyUser)
				if credErr != nil {
					return fmt.Errorf("failed retrieving credentials for cluster %s: %w", clusterID, credErr)
				}

				// The connection URI's username is the fixed "fly-user" the plan
				// requested credentials for, NOT whatever Username the credentials
				// response carries — invariant #6 keeps the URI user stable
				// regardless of any unexpected payload drift.
				uri, buildErr := buildConnectionURI(mpgutil.AppEndpoint(res), flyUser, creds.Password, flyDB)
				if buildErr != nil {
					return fmt.Errorf("failed to build connection URI for cluster %s: %w", clusterID, buildErr)
				}
				connectionURI = uri
				password = creds.Password

			case flaps.ManagedPostgresStatusFailed, flaps.ManagedPostgresStatusError:
				return fmt.Errorf("cluster creation failed")
			}

			if connectionURI != "" {
				break
			}

			time.Sleep(5 * time.Second)
		}

		return nil
	}); err != nil {
		return err
	}

	if params.JSONOutput {
		// fly mpg proxy listens on 127.0.0.1 and forwards to the cluster's
		// direct endpoint, not the pooler connection_string may use. fly-user
		// and fly-db are the same on both, so the same password works
		// through it.
		proxyURI := (&url.URL{
			Scheme: "postgres",
			User:   url.UserPassword(flyUser, password),
			Host:   "127.0.0.1:" + mpgutil.DefaultLocalProxyPort,
			Path:   "/" + flyDB,
		}).String()

		return render.JSON(io.Out, createResult{
			ID:                    clusterID,
			Name:                  params.Name,
			Organization:          params.OrgSlug,
			Region:                cluster.Region,
			Plan:                  params.Plan,
			VolumeSizeGB:          cluster.DiskSizeGB,
			PostGIS:               cluster.PostGISEnabled,
			ConnectionString:      connectionURI,
			ProxyCommand:          "fly mpg proxy " + clusterID + " --local-port " + mpgutil.DefaultLocalProxyPort,
			ProxyConnectionString: proxyURI,
			DashboardURL:          dashboardURL,
		})
	}

	fmt.Fprintf(io.Out, "\nManaged Postgres cluster created successfully!\n")
	fmt.Fprintf(io.Out, "  ID: %s\n", clusterID)
	fmt.Fprintf(io.Out, "  Name: %s\n", params.Name)
	fmt.Fprintf(io.Out, "  Organization: %s\n", params.OrgSlug)
	fmt.Fprintf(io.Out, "  Region: %s\n", cluster.Region)
	fmt.Fprintf(io.Out, "  Plan: %s\n", params.Plan)
	fmt.Fprintf(io.Out, "  Volume Size: %dGB\n", cluster.DiskSizeGB)
	fmt.Fprintf(io.Out, "  PostGIS: %t\n", cluster.PostGISEnabled)
	fmt.Fprintf(io.Out, "  Connection string: %s\n", connectionURI)
	printConnectHelp(io.Out, clusterID, password)

	return nil
}

// printConnectHelp explains that the connection string only resolves inside
// the organization's private network, and how to reach the cluster from
// anywhere else. Without it, psql run on a laptop fails with "could not
// translate host name" and nothing points at fly mpg connect or proxy.
func printConnectHelp(w stdio.Writer, clusterID, password string) {
	// fly mpg proxy listens on 127.0.0.1 by default.
	localURI := (&url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(flyUser, password),
		Host:   "127.0.0.1:" + mpgutil.DefaultLocalProxyPort,
		Path:   "/" + flyDB,
	}).String()

	fmt.Fprintf(w, "\nThe connection string works only from your organization's private network,\n")
	fmt.Fprintf(w, "such as your Fly apps (use `fly mpg attach` to give one to an app).\n")
	fmt.Fprintf(w, "From this machine:\n")
	fmt.Fprintf(w, "  fly mpg connect %s                # open psql\n", clusterID)
	fmt.Fprintf(w, "  fly mpg connect %s -f schema.sql  # run a SQL file\n", clusterID)
	fmt.Fprintf(w, "  fly mpg proxy %s                  # then connect any client to:\n", clusterID)
	fmt.Fprintf(w, "    %s\n", localURI)
}

// buildConnectionURI composes a connection URI for the given endpoint +
// credentials. The password is URL-escaped via
// url.UserPassword so that reserved characters in the password do not corrupt
// the URI.
//
// The endpoint Host/Port are validated before composition: a cluster that
// reports status "ready" can still carry a zero-valued endpoint during
// the propagation-lag race between readiness and endpoint population. Without
// this check, the function would silently return a broken URI such as
// "postgres://fly-user:secret@:0/fly-db" with a nil error.
func buildConnectionURI(endpoint flaps.ManagedPostgresEndpoint, username, password, dbName string) (string, error) {
	if endpoint.Host == "" || endpoint.Port == 0 {
		return "", fmt.Errorf("cluster ready but endpoint not yet available")
	}

	u := &url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(username, password),
		Host:   fmt.Sprintf("%s:%d", endpoint.Host, endpoint.Port),
		Path:   "/" + dbName,
	}

	return u.String(), nil
}
