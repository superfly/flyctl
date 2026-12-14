package cmdv2

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/olekukonko/tablewriter/pkg/twwidth"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

// Widths of the free-text columns in the query tables. --json has the full
// text.
const (
	// defaultQueryWidth applies when the output isn't a terminal.
	defaultQueryWidth = 60
	// minQueryWidth keeps a query recognizable in a narrow terminal, at the
	// cost of wrapped rows.
	minQueryWidth = 16
	maxNameWidth  = 20
)

// RunQueriesActive lists the sessions of a database and what they run. With no
// database, resolveDatabase picks one.
func RunQueriesActive(ctx context.Context, clusterID, database string) error {
	out := iostreams.FromContext(ctx).Out

	givenDatabase := database
	database, err := resolveDatabase(ctx, clusterID, givenDatabase)
	if err != nil {
		return err
	}

	queries, err := flapsutil.ListManagedPostgresActiveQueries(ctx, flapsutil.ClientFromContext(ctx), clusterID, database)
	if err != nil {
		if givenDatabase != "" && databaseMissing(ctx, clusterID, database, err) {
			return &apiRefusalError{
				msg: fmt.Sprintf("database %s not found in cluster %s; run `fly mpg databases list %s` to see its databases", database, clusterID, clusterID),
				err: err,
			}
		}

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
			query.PID.String(),
			tableText(query.User, maxNameWidth),
			tableText(query.ApplicationName, maxNameWidth),
			query.State,
			wait,
			formatSeconds(query.DurationSeconds),
			query.Query,
		})
	}

	return renderQueryTable(ctx, fmt.Sprintf("Active queries in database %s", database), rows,
		"PID", "User", "App", "State", "Wait", "Duration", "Query")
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
		fmt.Fprintf(out, "No slow queries found for cluster %s in the last %s\n", clusterID, formatLookback(lookback))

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
			query.Query,
		})
	}

	return renderQueryTable(ctx, "", rows, "Database", "User", "Calls", "Total", "Mean", "Max", "Query")
}

// databaseMissing reports whether a request about a database failed because
// the cluster has no such database. The API says so with a 404, or answers
// like any other failure inside the cluster, and then this looks at the
// cluster's databases.
func databaseMissing(ctx context.Context, clusterID, database string, err error) bool {
	var flapsErr *flaps.FlapsError
	if !errors.As(err, &flapsErr) {
		return false
	}
	switch flapsErr.ResponseStatusCode {
	case http.StatusNotFound:
		return apiErrorMessage(flapsErr) == "Database not found"
	case http.StatusInternalServerError:
	default:
		return false
	}

	databases, err := flapsutil.ClientFromContext(ctx).ListManagedPostgresDatabases(ctx, clusterID)

	return err == nil && !slices.ContainsFunc(databases, func(db flaps.ManagedPostgresDatabase) bool {
		return db.Name == database
	})
}

// renderQueryTable renders rows whose last column is a query, cut so a row
// fits the terminal.
func renderQueryTable(ctx context.Context, title string, rows [][]string, cols ...string) error {
	io := iostreams.FromContext(ctx)

	width := defaultQueryWidth
	if io.IsStdoutTTY() {
		width = queryWidth(io.TerminalWidth(), rows, cols)
	}

	last := len(cols) - 1
	for _, row := range rows {
		row[last] = tableText(row[last], width)
	}

	return render.Table(io.Out, title, rows, cols...)
}

// queryWidth returns the width left for the last column in a terminal of the
// given width.
func queryWidth(terminalWidth int, rows [][]string, cols []string) int {
	const (
		padding   = 2 // a space on each side of a cell
		separator = 1
	)

	left := terminalWidth - padding
	for i, col := range cols[:len(cols)-1] {
		widest := twwidth.Width(col)
		for _, row := range rows {
			widest = max(widest, twwidth.Width(row[i]))
		}
		left -= widest + padding + separator
	}

	return max(left, minQueryWidth)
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
// cut to limit terminal columns.
func tableText(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}

		return r
	}, s)

	if twwidth.Width(s) <= limit {
		return s
	}

	// Leave a column for the ellipsis.
	width := 0
	for i, r := range s {
		width += twwidth.Width(string(r))
		if width > limit-1 {
			return s[:i] + "…"
		}
	}

	return s
}

func formatSeconds(seconds float64) string {
	// Each unit is chosen from the rounded value, so 0.99996 is 1.00s and not
	// 1000.0ms.
	if ms := math.Round(seconds*1e4) / 10; ms < 1000 {
		return strconv.FormatFloat(ms, 'f', 1, 64) + "ms"
	}
	if s := math.Round(seconds*100) / 100; s < 60 {
		return strconv.FormatFloat(s, 'f', 2, 64) + "s"
	}

	return time.Duration(seconds * float64(time.Second)).Round(time.Second).String()
}

// formatLookback writes a duration without the zero units of its String, such
// as 1h or 1h30m, and whole days as 7d.
func formatLookback(d time.Duration) string {
	const day = 24 * time.Hour
	if d > day && d%day == 0 {
		return strconv.FormatInt(int64(d/day), 10) + "d"
	}

	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}

	return s
}
