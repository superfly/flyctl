package cmdv2

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

// Widths of the free-text columns in the query tables. --json has the full
// text.
const (
	maxQueryWidth = 60
	maxNameWidth  = 20
)

// RunQueriesActive lists the sessions of a database and what they run. With no
// database, resolveDatabase picks one.
func RunQueriesActive(ctx context.Context, clusterID, database string) error {
	out := iostreams.FromContext(ctx).Out

	database, err := resolveDatabase(ctx, clusterID, database)
	if err != nil {
		return err
	}

	queries, err := flapsutil.ListManagedPostgresActiveQueries(ctx, flapsutil.ClientFromContext(ctx), clusterID, database)
	if err != nil {
		return clusterRequestError(fmt.Sprintf("failed to list active queries in database %s of cluster %s", database, clusterID), clusterID, err)
	}

	if config.FromContext(ctx).JSONOutput {
		if queries == nil {
			queries = []flapsutil.ManagedPostgresActiveQuery{}
		}

		return render.JSON(out, queries)
	}

	if len(queries) == 0 {
		fmt.Fprintf(out, "No active queries in database %s of cluster %s\n", database, clusterID)

		return nil
	}

	rows := make([][]string, 0, len(queries))
	for _, query := range queries {
		wait := query.WaitEventType
		if query.WaitEvent != "" {
			wait = strings.TrimPrefix(wait+":"+query.WaitEvent, ":")
		}
		rows = append(rows, []string{
			strconv.FormatInt(query.PID, 10),
			tableText(query.User, maxNameWidth),
			tableText(query.ApplicationName, maxNameWidth),
			query.State,
			wait,
			formatSeconds(query.DurationSeconds),
			tableText(query.Query, maxQueryWidth),
		})
	}

	return render.Table(out, fmt.Sprintf("Active queries in database %s", database), rows,
		"PID", "User", "Application", "State", "Wait", "Duration", "Query")
}

// RunQueriesSlow lists the queries of a cluster with the highest total
// execution time, from statistics collected within lookback.
func RunQueriesSlow(ctx context.Context, clusterID string, lookback time.Duration) error {
	out := iostreams.FromContext(ctx).Out

	queries, err := flapsutil.ListManagedPostgresSlowQueries(ctx, flapsutil.ClientFromContext(ctx), clusterID, lookback)
	if err != nil {
		return clusterRequestError("failed to list slow queries for cluster "+clusterID, clusterID, err)
	}

	if config.FromContext(ctx).JSONOutput {
		if queries == nil {
			queries = []flapsutil.ManagedPostgresSlowQuery{}
		}

		return render.JSON(out, queries)
	}

	if len(queries) == 0 {
		fmt.Fprintf(out, "No slow queries found for cluster %s\n", clusterID)

		return nil
	}

	rows := make([][]string, 0, len(queries))
	for _, query := range queries {
		rows = append(rows, []string{
			tableText(query.Database, maxNameWidth),
			tableText(query.User, maxNameWidth),
			strconv.FormatInt(query.Calls, 10),
			formatSeconds(query.TotalExecTimeSeconds),
			formatSeconds(query.MeanExecTimeSeconds),
			formatSeconds(query.MaxExecTimeSeconds),
			tableText(query.Query, maxQueryWidth),
		})
	}

	return render.Table(out, "", rows, "Database", "User", "Calls", "Total", "Mean", "Max", "Query")
}

// clusterRequestError describes a failed request about a cluster that was
// found a moment ago. The API answers a token without access as if the
// cluster didn't exist, so a 404 says both. Other answers carry the API's own
// message, such as a paused cluster that is waking up.
func clusterRequestError(what, clusterID string, err error) error {
	var flapsErr *flaps.FlapsError
	if errors.As(err, &flapsErr) {
		switch flapsErr.ResponseStatusCode {
		case http.StatusNotFound:
			return &apiRefusalError{
				msg: fmt.Sprintf("%s: the cluster was not found, or your token doesn't have access to do this", what),
				err: err,
			}
		case http.StatusGone:
			return &apiRefusalError{
				msg: fmt.Sprintf("cluster %s has been deleted", clusterID),
				err: err,
			}
		}
	}

	return fmt.Errorf("%s: %w", what, err)
}

// tableText makes s fit a table cell: one line, without control characters,
// cut to limit characters.
func tableText(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}

		return r
	}, s)

	if runes := []rune(s); len(runes) > limit {
		return string(runes[:limit-1]) + "…"
	}

	return s
}

func formatSeconds(seconds float64) string {
	switch {
	case seconds < 1:
		return strconv.FormatFloat(seconds*1000, 'f', 1, 64) + "ms"
	case seconds < 60:
		return strconv.FormatFloat(seconds, 'f', 2, 64) + "s"
	default:
		return time.Duration(seconds * float64(time.Second)).Round(time.Second).String()
	}
}
