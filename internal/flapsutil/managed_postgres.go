package flapsutil

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	clientsignals "github.com/superfly/client-signals/go"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/requestauth"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/uiex/mpg"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

// This file calls the Managed Postgres routes of the Machines API that fly-go
// has no methods for, as app_secrets.go does for a secrets route. The client
// builds each request, so the base URL and the credentials are the ones its
// own methods use, and failures are *flaps.FlapsError like theirs.

// ManagedPostgresActiveQuery is a database session and its query. Durations
// are in seconds.
type ManagedPostgresActiveQuery struct {
	// The API sends the PID as a string. json.Number reads that or a number,
	// and is written as a number.
	PID                  json.Number `json:"pid"`
	Database             string      `json:"database"`
	User                 string      `json:"user"`
	ApplicationName      string      `json:"application_name"`
	Client               string      `json:"client"`
	State                string      `json:"state"`
	WaitEventType        string      `json:"wait_event_type"`
	WaitEvent            string      `json:"wait_event"`
	DurationSeconds      float64     `json:"duration_seconds"`
	StateDurationSeconds float64     `json:"state_duration_seconds"`
	Query                string      `json:"query"`
}

// ManagedPostgresSlowQuery is a query pattern with its cumulative execution
// statistics. Times are in seconds.
type ManagedPostgresSlowQuery struct {
	QueryID              string  `json:"query_id"`
	Query                string  `json:"query"`
	Database             string  `json:"database"`
	User                 string  `json:"user"`
	Calls                int64   `json:"calls"`
	TotalExecTimeSeconds float64 `json:"total_exec_time_seconds"`
	MeanExecTimeSeconds  float64 `json:"mean_exec_time_seconds"`
	MaxExecTimeSeconds   float64 `json:"max_exec_time_seconds"`
}

// ListManagedPostgresActiveQueries lists the activity in a database of the
// cluster identified by id. The API requires a database.
func ListManagedPostgresActiveQueries(ctx context.Context, client FlapsClient, id, database string) ([]ManagedPostgresActiveQuery, error) {
	query := url.Values{"database": {database}}
	path := fmt.Sprintf("/postgres/%s/queries/active?%s", url.PathEscape(id), query.Encode())

	var response struct {
		Data []ManagedPostgresActiveQuery `json:"data"`
	}
	if err := sendAPIRequest(ctx, client, http.MethodGet, path, nil, &response); err != nil {
		return nil, err
	}

	return response.Data, nil
}

// ListManagedPostgresSlowQueries lists the queries with the highest total
// execution time of the cluster identified by id. lookback is how old the
// statistics may be, in whole seconds; they are cumulative whatever it is.
func ListManagedPostgresSlowQueries(ctx context.Context, client FlapsClient, id string, lookback time.Duration) ([]ManagedPostgresSlowQuery, error) {
	query := url.Values{"range": {strconv.FormatInt(int64(lookback/time.Second), 10)}}
	path := fmt.Sprintf("/postgres/%s/queries/slow?%s", url.PathEscape(id), query.Encode())

	var response struct {
		Data []ManagedPostgresSlowQuery `json:"data"`
	}
	if err := sendAPIRequest(ctx, client, http.MethodGet, path, nil, &response); err != nil {
		return nil, err
	}

	return response.Data, nil
}

// DeleteManagedPostgresDatabase drops a database of the cluster identified by
// id, closing the connections to it.
func DeleteManagedPostgresDatabase(ctx context.Context, client FlapsClient, id, database string) error {
	// Escaping leaves these as they are, and a server or proxy that cleans
	// the path would then see a DELETE of the cluster itself.
	if database == "" || database == "." || database == ".." {
		return fmt.Errorf("invalid database name %q", database)
	}

	path := fmt.Sprintf("/postgres/%s/databases/%s", url.PathEscape(id), url.PathEscape(database))

	// A retry after an answer that hides a finished drop would report the
	// database as missing.
	ctx = fly.WithoutHTTPRetries(ctx)

	return sendAPIRequest(ctx, client, http.MethodDelete, path, nil, nil)
}

// errResponseNotDecoded reports that sendAPIRequest got a 2xx answer, so the
// request went through, but couldn't decode its body.
var errResponseNotDecoded = errors.New("failed decoding response")

// sendAPIRequest sends a request to the Machines API through client, with in
// as its JSON body when it is not nil, and decodes a 2xx answer into out when
// out is not nil. Other answers are a *flaps.FlapsError.
func sendAPIRequest(ctx context.Context, client FlapsClient, method, path string, in, out any) error {
	req, err := client.NewRequest(ctx, method, path, in, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", buildinfo.UserAgent())

	signals := clientsignals.DetectOnce()
	transport := signals.WrapTransport(tracing.NewTransport(requestauth.Transport(nil)))
	httpClient, err := fly.NewHTTPClient(logger.MaybeFromContext(ctx), otelhttp.NewTransport(transport))
	if err != nil {
		return fmt.Errorf("can't set up HTTP client: %w", err)
	}

	res, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return fmt.Errorf("failed to read response body: %w", err)
	}

	if res.StatusCode < 200 || res.StatusCode > 299 {
		return &flaps.FlapsError{
			OriginalError:      apiError(res.StatusCode, body),
			ResponseStatusCode: res.StatusCode,
			ResponseBody:       body,
			FlyRequestId:       res.Header.Get("fly-request-id"),
		}
	}

	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("%w: %w", errResponseNotDecoded, err)
	}

	return nil
}

func apiError(status int, body []byte) error {
	var payload struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &payload) == nil && strings.TrimSpace(payload.Error) != "" {
		return errors.New(payload.Error)
	}

	return fmt.Errorf("the API returned status %d: %s", status, mpg.ResponseSnippet(status, body))
}
