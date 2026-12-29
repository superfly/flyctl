package flapsutil

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
)

func TestCreateAppSecret(t *testing.T) {
	for _, tt := range []struct {
		name         string
		status       int
		body         string
		wantVersion  uint64
		wantErr      string
		wantConflict bool
		wantMissing  bool
	}{
		{name: "created", status: http.StatusCreated, body: `{"name":"DATABASE_URL","version":12}`, wantVersion: 12},
		// The request went through, so the secret exists; only the version is unknown.
		{name: "created, unreadable answer", status: http.StatusCreated, body: "", wantVersion: 0},
		{name: "conflict", status: http.StatusConflict, body: `{"error":"already_exists"}`, wantErr: "already_exists", wantConflict: true},
		{name: "route missing", status: http.StatusNotFound, body: "404 page not found\n", wantMissing: true},
		{name: "method not allowed", status: http.StatusMethodNotAllowed, wantMissing: true},
		{name: "app missing", status: http.StatusNotFound, body: `{"error":"app not found"}`, wantErr: "app not found"},
		{name: "forbidden", status: http.StatusForbidden, body: `{"error":"permission_denied"}`, wantErr: "permission_denied"},
		// A retry could find the secret this call created and report a conflict.
		{name: "is not retried", status: http.StatusServiceUnavailable, body: `{"error":"unavailable"}`, wantErr: "unavailable"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var requests []string
			var bodies []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.Method+" "+r.URL.EscapedPath())
				body, _ := io.ReadAll(r.Body)
				bodies = append(bodies, string(body))
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			t.Cleanup(server.Close)
			t.Setenv("FLY_FLAPS_BASE_URL", server.URL)

			client, err := flaps.NewWithOptions(t.Context(), flaps.NewClientOpts{Tokens: tokens.Parse("FlyV1 fake")})
			require.NoError(t, err)

			resp, err := CreateAppSecret(t.Context(), client, "my app", "DATABASE_URL", "postgres://u:p@h/db")
			require.Equal(t, []string{"POST /v1/apps/my%20app/secrets/DATABASE_URL/create"}, requests)
			require.Equal(t, []string{`{"value":"postgres://u:p@h/db"}`}, bodies)
			require.Equal(t, tt.wantConflict, IsSecretConflict(err))
			require.Equal(t, tt.wantMissing, IsMissingRoute(err))

			switch {
			case tt.wantMissing:
				var flapsErr *flaps.FlapsError
				require.ErrorAs(t, err, &flapsErr)
				require.Equal(t, tt.status, flapsErr.ResponseStatusCode)
				require.Nil(t, resp)
			case tt.wantErr != "":
				require.EqualError(t, err, tt.wantErr)
				require.Nil(t, resp)
			default:
				require.NoError(t, err)
				require.Equal(t, tt.wantVersion, resp.Version)
			}
		})
	}
}
