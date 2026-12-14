package cmdv2

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
)

type machinesAPIResponse struct {
	status int
	body   string
}

// machinesAPIContext returns a context whose flaps client talks to a server
// that answers "METHOD /escaped/path?query" from responses, and the requests
// it got.
func machinesAPIContext(t *testing.T, jsonOutput bool, responses map[string]machinesAPIResponse) (context.Context, *bytes.Buffer, *[]string) {
	t.Helper()

	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := r.Method + " " + r.URL.RequestURI()
		requests = append(requests, request)
		if r.Header.Get("Authorization") == "" {
			t.Errorf("%s has no Authorization header", request)
		}

		response, ok := responses[request]
		if !ok {
			t.Errorf("unexpected request: %s", request)
			w.WriteHeader(http.StatusNotImplemented)

			return
		}
		w.Header().Set("fly-request-id", "req-1")
		w.WriteHeader(response.status)
		_, _ = io.WriteString(w, response.body)
	}))
	t.Cleanup(server.Close)
	t.Setenv("FLY_FLAPS_BASE_URL", server.URL)

	client, err := flaps.NewWithOptions(t.Context(), flaps.NewClientOpts{Tokens: tokens.Parse("FlyV1 fake")})
	require.NoError(t, err)

	ctx, stdout := databasesTestContext(t, jsonOutput)

	return flapsutil.NewContextWithClient(ctx, client), stdout, &requests
}

func TestRunQueriesActive(t *testing.T) {
	const request = "GET /v1/postgres/mpg-123/queries/active?database=app+db"
	longQuery := "SELECT\n  " + strings.Repeat("column_name, ", 25) + "id FROM widgets"
	// The API sends the PID as a string.
	body := `{"data":[{"pid":"1234","database":"app db","user":"fly-user","application_name":"my-app\u001b[31m",` +
		`"client":"10.0.0.1","state":"active","wait_event_type":"Lock","wait_event":"relation",` +
		`"duration_seconds":12.4,"state_duration_seconds":2.5,"query":"` + strings.ReplaceAll(longQuery, "\n", `\n`) + `"}]}`

	t.Run("table", func(t *testing.T) {
		ctx, stdout, _ := machinesAPIContext(t, false, map[string]machinesAPIResponse{request: {200, body}})
		require.NoError(t, RunQueriesActive(ctx, "mpg-123", "app db"))
		for _, want := range []string{"1234", "fly-user", "my-app", "active", "Lock:relation", "12.40s", "SELECT column_name, ", "…"} {
			require.Contains(t, stdout.String(), want)
		}
		require.NotContains(t, stdout.String(), "FROM widgets")
		require.NotContains(t, stdout.String(), "\x1b[31m")
	})

	t.Run("json has every field and the full query", func(t *testing.T) {
		ctx, stdout, _ := machinesAPIContext(t, true, map[string]machinesAPIResponse{request: {200, body}})
		require.NoError(t, RunQueriesActive(ctx, "mpg-123", "app db"))
		want := strings.TrimSuffix(strings.TrimPrefix(body, `{"data":`), "}")
		require.JSONEq(t, strings.Replace(want, `"1234"`, "1234", 1), stdout.String())
	})

	t.Run("accepts a numeric PID", func(t *testing.T) {
		ctx, stdout, _ := machinesAPIContext(t, true, map[string]machinesAPIResponse{
			request: {200, strings.Replace(body, `"1234"`, "1234", 1)},
		})
		require.NoError(t, RunQueriesActive(ctx, "mpg-123", "app db"))
		require.Contains(t, stdout.String(), `"pid": 1234,`)
	})

	t.Run("empty", func(t *testing.T) {
		for jsonOutput, want := range map[bool]string{
			true:  "[]\n",
			false: "No active queries in database app db of cluster mpg-123\n",
		} {
			ctx, stdout, _ := machinesAPIContext(t, jsonOutput, map[string]machinesAPIResponse{request: {200, `{"data":[]}`}})
			require.NoError(t, RunQueriesActive(ctx, "mpg-123", "app db"))
			require.Equal(t, want, stdout.String())
		}
	})

	t.Run("uses the cluster's only database", func(t *testing.T) {
		ctx, _, requests := machinesAPIContext(t, false, map[string]machinesAPIResponse{
			"GET /v1/postgres/mpg-123/databases":                      {200, `{"data":[{"name":"fly-db"}]}`},
			"GET /v1/postgres/mpg-123/queries/active?database=fly-db": {200, `{"data":[]}`},
		})
		require.NoError(t, RunQueriesActive(ctx, "mpg-123", ""))
		require.Len(t, *requests, 2)
	})

	t.Run("needs --database to choose without a terminal", func(t *testing.T) {
		ctx, _, _ := machinesAPIContext(t, false, map[string]machinesAPIResponse{
			"GET /v1/postgres/mpg-123/databases": {200, `{"data":[{"name":"a"},{"name":"b"}]}`},
		})
		require.ErrorContains(t, RunQueriesActive(ctx, "mpg-123", ""), "pass --database")
	})

	for _, tt := range []struct {
		name, want string
		response   machinesAPIResponse
	}{
		{"waking", "The cluster is waking up. Please retry shortly.", machinesAPIResponse{503, `{"error":"The cluster is waking up. Please retry shortly."}`}},
		{"no access", "your token doesn't have access", machinesAPIResponse{404, `{"error":"Cluster not found"}`}},
		{"deleted", "cluster mpg-123 has been deleted", machinesAPIResponse{410, `{"error":"This cluster has been deleted"}`}},
		{"not JSON", "the API returned status 502: <html>bad gateway</html>", machinesAPIResponse{502, "<html>bad\ngateway</html>"}},
	} {
		t.Run("error: "+tt.name, func(t *testing.T) {
			ctx, _, _ := machinesAPIContext(t, false, map[string]machinesAPIResponse{request: tt.response})
			err := RunQueriesActive(ctx, "mpg-123", "app db")
			require.ErrorContains(t, err, tt.want)
			require.Equal(t, "req-1", flaps.GetErrorRequestID(err))
		})
	}
}

func TestRunQueriesSlow(t *testing.T) {
	const (
		request = "GET /v1/postgres/mpg-123/queries/slow?range=900"
		data    = `[{"query_id":"-42","query":"SELECT * FROM widgets WHERE id = $1","database":"app","user":"fly-user",` +
			`"calls":12,"total_exec_time_seconds":3723,"mean_exec_time_seconds":2.8,"max_exec_time_seconds":0.0123}]`
	)

	t.Run("table", func(t *testing.T) {
		ctx, stdout, _ := machinesAPIContext(t, false, map[string]machinesAPIResponse{request: {200, `{"data":` + data + `}`}})
		require.NoError(t, RunQueriesSlow(ctx, "mpg-123", 15*time.Minute))
		for _, want := range []string{"app", "fly-user", "12", "1h2m3s", "2.80s", "12.3ms", "SELECT * FROM widgets WHERE id = $1"} {
			require.Contains(t, stdout.String(), want)
		}
	})

	t.Run("json", func(t *testing.T) {
		ctx, stdout, _ := machinesAPIContext(t, true, map[string]machinesAPIResponse{request: {200, `{"data":` + data + `}`}})
		require.NoError(t, RunQueriesSlow(ctx, "mpg-123", 15*time.Minute))
		require.JSONEq(t, data, stdout.String())
	})

	t.Run("empty json", func(t *testing.T) {
		ctx, stdout, _ := machinesAPIContext(t, true, map[string]machinesAPIResponse{request: {200, `{"data":[]}`}})
		require.NoError(t, RunQueriesSlow(ctx, "mpg-123", 15*time.Minute))
		require.Equal(t, "[]\n", stdout.String())
	})

	t.Run("API error", func(t *testing.T) {
		ctx, _, _ := machinesAPIContext(t, false, map[string]machinesAPIResponse{
			request: {500, `{"error":"Unable to load slow query metrics from Prometheus"}`},
		})
		require.ErrorContains(t, RunQueriesSlow(ctx, "mpg-123", 15*time.Minute),
			"failed to list slow queries for cluster mpg-123: Unable to load slow query metrics from Prometheus")
	})
}

func TestRunDatabasesDelete(t *testing.T) {
	const request = "DELETE /v1/postgres/mpg-123/databases/my%2Fdb"
	deleted := machinesAPIResponse{200, `{"data":{"name":"my/db"}}`}

	for _, tt := range []struct {
		name       string
		json       bool
		database   string
		yes        bool
		response   *machinesAPIResponse
		wantOutput string
		wantErr    string
	}{
		{name: "deletes with --yes", database: "my/db", yes: true, response: &deleted, wantOutput: "Database my/db deleted from cluster mpg-123"},
		{name: "json", json: true, database: "my/db", yes: true, response: &deleted, wantOutput: "{\n    \"name\": \"my/db\"\n}\n"},
		{name: "refuses without --yes", database: "my/db", wantErr: "--yes flag must be specified when not running interactively"},
		{name: "json refuses without --yes", json: true, database: "my/db", wantErr: "--yes flag must be specified when using --json"},
		{name: "refuses without --name", yes: true, wantErr: "--name flag when not running interactively"},
		{name: "json refuses without --name", json: true, yes: true, wantErr: "--name flag when using --json"},
		{name: "never sends a name that is a path step", database: "..", yes: true, wantErr: `invalid database name ".."`},
		{
			name: "missing database", database: "my/db", yes: true,
			response: &machinesAPIResponse{404, `{"error":"Database not found"}`},
			wantErr:  "database my/db not found in cluster mpg-123",
		},
		{
			name: "token can't change the cluster", database: "my/db", yes: true,
			response: &machinesAPIResponse{404, `{"error":"Cluster not found"}`},
			wantErr:  "your token doesn't have access",
		},
		{
			name: "system database", database: "my/db", yes: true,
			response: &machinesAPIResponse{400, `{"error":"cannot drop system database"}`},
			wantErr:  "failed to delete database my/db from cluster mpg-123: cannot drop system database",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			responses := map[string]machinesAPIResponse{}
			if tt.response != nil {
				responses[request] = *tt.response
			}
			ctx, stdout, requests := machinesAPIContext(t, tt.json, responses)
			flag.FromContext(ctx).Bool("yes", tt.yes, "")
			require.NoError(t, flag.SetString(ctx, "name", tt.database))

			err := RunDatabasesDelete(ctx, "mpg-123", "my-cluster")
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			if tt.response == nil {
				require.Empty(t, *requests)
			} else {
				require.Equal(t, []string{request}, *requests)
			}
			if tt.json && err == nil {
				require.Equal(t, tt.wantOutput, stdout.String())
			} else {
				require.Contains(t, stdout.String(), tt.wantOutput)
			}
		})
	}
}
