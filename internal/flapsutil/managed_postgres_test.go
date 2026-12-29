package flapsutil

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
)

func TestDeleteManagedPostgresDatabaseErrors(t *testing.T) {
	for _, tt := range []struct {
		name    string
		status  int
		body    string
		wantErr string
	}{
		// A second DELETE after a drop that went through would be a 404.
		{"is not retried", http.StatusServiceUnavailable, `{"error":"unavailable"}`, "unavailable"},
		{"keeps the API's message", http.StatusBadRequest, `{"error":"cannot drop system database"}`, "cannot drop system database"},
		{"describes a body that is not JSON", http.StatusBadGateway, "<html>bad\ngateway</html>", "the API returned status 502: <html>bad gateway</html>"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.Method+" "+r.URL.RequestURI())
				w.Header().Set("fly-request-id", "req-1")
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			t.Cleanup(server.Close)
			t.Setenv("FLY_FLAPS_BASE_URL", server.URL)

			client, err := flaps.NewWithOptions(t.Context(), flaps.NewClientOpts{Tokens: tokens.Parse("FlyV1 fake")})
			require.NoError(t, err)

			err = DeleteManagedPostgresDatabase(t.Context(), client, "mpg-123", "app")
			require.EqualError(t, err, tt.wantErr)
			require.Equal(t, []string{"DELETE /v1/postgres/mpg-123/databases/app"}, requests)

			var flapsErr *flaps.FlapsError
			require.True(t, errors.As(err, &flapsErr))
			require.Equal(t, tt.status, flapsErr.ResponseStatusCode)
			require.Equal(t, "req-1", flapsErr.FlyRequestId)
		})
	}
}
