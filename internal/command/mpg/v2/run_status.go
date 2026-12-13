package cmdv2

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/uiex/mpg"
	mpgv2 "github.com/superfly/flyctl/internal/uiex/mpg/v2"
	"github.com/superfly/flyctl/iostreams"
)

// RunStatus shows cluster status.
//
// Human output prefers the public Machines API; the legacy MPGv2 client is
// used only as a fallback when the public API returns a classified 404.
// Other public API errors are propagated without falling back.
//
// --json keeps the legacy response for its credentials and fills in missing
// attachments from the cluster already resolved by the caller.
func RunStatus(ctx context.Context, cluster *mpg.Cluster) error {
	if config.FromContext(ctx).JSONOutput {
		return runStatusLegacy(ctx, cluster)
	}

	return runStatusHuman(ctx, cluster.Id)
}

func runStatusHuman(ctx context.Context, clusterID string) error {
	out := iostreams.FromContext(ctx).Out

	cluster, err := flapsutil.ClientFromContext(ctx).GetManagedPostgresCluster(ctx, clusterID)
	useLegacy := errors.Is(err, flaps.ErrFlapsNotFound)
	if err != nil && !useLegacy {
		return fmt.Errorf("failed retrieving details for cluster %s: %w", clusterID, err)
	}

	var (
		id, name, org, region, statusVal, directIP string
		usedStorage, allocatedStorage              string
		replicas                                   int
	)

	if useLegacy {
		legacyResp, legacyErr := mpgv2.ClientFromContext(ctx).GetClusterById(ctx, clusterID)
		if legacyErr != nil {
			return fmt.Errorf("failed retrieving details for cluster %s: %w", clusterID, legacyErr)
		}
		id = legacyResp.Data.Id
		name = legacyResp.Data.Name
		org = legacyResp.Data.Organization.Slug
		region = legacyResp.Data.Region
		statusVal = legacyResp.Data.Status
		usedStorage = gbString(legacyResp.Data.StorageUsedBytes)
		allocatedStorage = gbString(legacyResp.Data.StorageProvisionedBytes)
		replicas = legacyResp.Data.Replicas
		directIP = legacyResp.Data.IpAssignments.Direct
	} else {
		id = cluster.ID
		name = cluster.Name
		org = cluster.Organization.Slug
		region = cluster.Region
		statusVal = cluster.Status
		usedStorage = gbString(cluster.StorageUsedBytes)
		allocatedStorage = gbString(cluster.StorageProvisionedBytes)
		replicas = cluster.Replicas
		// Render the public endpoint host only to preserve the legacy Direct
		// column's bare-address and empty-host behavior.
		directIP = cluster.Endpoints.Primary.Direct.Host
	}

	rows := [][]string{{
		id,
		name,
		org,
		region,
		statusVal,
		usedStorage,
		allocatedStorage,
		strconv.Itoa(replicas),
		directIP,
	}}

	return render.VerticalTable(out, "Cluster Status", rows,
		"ID",
		"Name",
		"Organization",
		"Region",
		"Status",
		"Total Used Storage (GB)",
		"Total Allocated Storage (GB)",
		"Replicas",
		"Direct IP",
	)
}

// runStatusLegacy renders the legacy MPGv2 response as JSON, preserving its
// historical shape (including the credentials envelope).
func runStatusLegacy(ctx context.Context, cluster *mpg.Cluster) error {
	out := iostreams.FromContext(ctx).Out

	clusterDetails, err := mpgv2.ClientFromContext(ctx).GetClusterById(ctx, cluster.Id)
	if err != nil {
		return fmt.Errorf("failed retrieving details for cluster %s: %w", cluster.Id, err)
	}

	if clusterDetails.Data.AttachedApps == nil {
		clusterDetails.Data.AttachedApps = cluster.AttachedApps
	}

	return render.JSON(out, clusterDetails)
}

// One decimal and N/A for the unmeasured case, matching the dashboard.
func gbString(bytes *int64) string {
	if bytes == nil {
		return "N/A"
	}

	return strconv.FormatFloat(float64(*bytes)/(1<<30), 'f', 1, 64)
}
