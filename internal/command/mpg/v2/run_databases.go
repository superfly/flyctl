package cmdv2

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/render"
	mpgv2 "github.com/superfly/flyctl/internal/uiex/mpg/v2"
	"github.com/superfly/flyctl/iostreams"
)

func RunDatabasesList(ctx context.Context, clusterID string) error {
	cfg := config.FromContext(ctx)
	out := iostreams.FromContext(ctx).Out
	flapsClient := flapsutil.ClientFromContext(ctx)

	databases, err := flapsClient.ListManagedPostgresDatabases(ctx, clusterID)
	if errors.Is(err, flaps.ErrFlapsNotFound) {
		response, legacyErr := mpgv2.ClientFromContext(ctx).ListDatabases(ctx, clusterID)
		if legacyErr != nil {
			return fmt.Errorf("failed to list databases for cluster %s: %w", clusterID, legacyErr)
		}
		databases = make([]flaps.ManagedPostgresDatabase, 0, len(response.Data))
		for _, db := range response.Data {
			databases = append(databases, flaps.ManagedPostgresDatabase{Name: db.Name})
		}
	} else if err != nil {
		return fmt.Errorf("failed to list databases for cluster %s: %w", clusterID, err)
	}

	if len(databases) == 0 {
		fmt.Fprintf(out, "No databases found for cluster %s\n", clusterID)

		return nil
	}

	if cfg.JSONOutput {
		return render.JSON(out, databases)
	}

	rows := make([][]string, 0, len(databases))
	for _, db := range databases {
		rows = append(rows, []string{
			db.Name,
		})
	}

	return render.Table(out, "", rows, "Name")
}

func RunDatabasesCreate(ctx context.Context, clusterID string) error {
	out := iostreams.FromContext(ctx).Out
	flapsClient := flapsutil.ClientFromContext(ctx)

	dbName := flag.GetString(ctx, "name")
	if dbName == "" {
		io := iostreams.FromContext(ctx)
		if !io.IsInteractive() {
			return prompt.NonInteractiveError("database name must be specified with --name flag when not running interactively")
		}
		err := prompt.String(ctx, &dbName, "Enter database name:", "", true)
		if err != nil {
			return err
		}
		if dbName == "" {
			return fmt.Errorf("database name cannot be empty")
		}
	}

	fmt.Fprintf(out, "Creating database %s in cluster %s...\n", dbName, clusterID)

	created, err := flapsClient.CreateManagedPostgresDatabase(ctx, clusterID, flaps.CreateManagedPostgresDatabaseRequest{Name: dbName})
	if errors.Is(err, flaps.ErrFlapsNotFound) {
		legacyErr := mpgv2.ClientFromContext(ctx).CreateDatabase(ctx, clusterID, mpgv2.CreateDatabaseInput{Name: dbName})
		if legacyErr != nil {
			return fmt.Errorf("failed to create database: %w", legacyErr)
		}
	} else if err != nil {
		return fmt.Errorf("failed to create database: %w", err)
	}

	fmt.Fprintf(out, "Database created successfully!\n")
	name := created.Name
	if name == "" {
		name = dbName
	}
	fmt.Fprintf(out, "  Name: %s\n", name)

	return nil
}

// RunDatabasesDelete deletes a database after a confirmation that names it
// and its cluster.
func RunDatabasesDelete(ctx context.Context, clusterID, clusterName string) error {
	var (
		io          = iostreams.FromContext(ctx)
		jsonOutput  = config.FromContext(ctx).JSONOutput
		flapsClient = flapsutil.ClientFromContext(ctx)
	)

	dbName := flag.GetString(ctx, "name")
	if dbName == "" {
		if jsonOutput {
			return prompt.NonInteractiveError("database name must be specified with --name flag when using --json")
		}
		if !io.IsInteractive() {
			return prompt.NonInteractiveError("database name must be specified with --name flag when not running interactively")
		}

		databases, err := listDatabasesPublicFirst(ctx, flapsClient, mpgv2.ClientFromContext(ctx), clusterID)
		if err != nil {
			return fmt.Errorf("failed to list databases for cluster %s: %w", clusterID, err)
		}
		if len(databases) == 0 {
			return fmt.Errorf("no databases found in cluster %s", clusterID)
		}

		options := make([]string, 0, len(databases))
		for _, db := range databases {
			options = append(options, db.Name)
		}

		var index int
		if err := prompt.Select(ctx, &index, "Select database to delete:", "", options...); err != nil {
			return err
		}
		dbName = databases[index].Name
	}

	if !flag.GetYes(ctx) {
		if jsonOutput {
			return prompt.NonInteractiveError("--yes flag must be specified when using --json")
		}

		const msg = "Deleting a database is not reversible. All its data will be permanently lost."
		fmt.Fprintln(io.ErrOut, io.ColorScheme().Red(msg))

		switch confirmed, err := prompt.Confirmf(ctx, "Delete database %s from cluster %s (%s)? This cannot be undone.", dbName, clusterName, clusterID); {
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

	if !jsonOutput {
		fmt.Fprintf(io.Out, "Deleting database %s from cluster %s...\n", dbName, clusterID)
	}

	if err := flapsutil.DeleteManagedPostgresDatabase(ctx, flapsClient, clusterID, dbName); err != nil {
		// A missing database and a cluster the token can't change are both
		// a 404; only the message tells them apart.
		var flapsErr *flaps.FlapsError
		if errors.As(err, &flapsErr) && flapsErr.ResponseStatusCode == http.StatusNotFound &&
			apiErrorMessage(flapsErr) == "Database not found" {
			return &apiRefusalError{
				msg: fmt.Sprintf("database %s not found in cluster %s", dbName, clusterID),
				err: err,
			}
		}

		return clusterRequestError(fmt.Sprintf("failed to delete database %s from cluster %s", dbName, clusterID), clusterID, err)
	}

	if jsonOutput {
		return render.JSON(io.Out, flaps.ManagedPostgresDatabase{Name: dbName})
	}

	fmt.Fprintf(io.Out, "Database %s deleted from cluster %s\n", dbName, clusterID)

	return nil
}
