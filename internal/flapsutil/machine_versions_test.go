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

func versionsServer(t *testing.T, status int, body string) (*flaps.Client, *[]string) {
	t.Helper()

	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.RequestURI())
		w.Header().Set("fly-request-id", "req-1")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	t.Setenv("FLY_FLAPS_BASE_URL", server.URL)

	client, err := flaps.NewWithOptions(t.Context(), flaps.NewClientOpts{Tokens: tokens.Parse("FlyV1 fake")})
	require.NoError(t, err)

	return client, &requests
}

func TestListMachineVersions(t *testing.T) {
	client, requests := versionsServer(t, http.StatusOK, `[
		{"version":"01JF2Q7X3V9ZK8B5N6M4C2D1E0","user_config":{"image":"nginx:1","metadata":{"team":"a"}}},
		{"version":"01JF3A0B1C2D3E4F5G6H7J8K9M","user_config":{"image":"nginx:2"}}
	]`)

	versions, err := ListMachineVersions(t.Context(), client, "my-app", "148e272a432968")
	require.NoError(t, err)
	require.Equal(t, []string{"GET /v1/apps/my-app/machines/148e272a432968/versions"}, *requests)
	require.Len(t, versions, 2)
	require.Equal(t, "01JF2Q7X3V9ZK8B5N6M4C2D1E0", versions[0].Version)
	require.Equal(t, "nginx:1", versions[0].UserConfig.Image)
	require.Equal(t, map[string]string{"team": "a"}, versions[0].UserConfig.Metadata)
	require.Equal(t, "nginx:2", versions[1].UserConfig.Image)
}

func TestListMachineVersionsErrors(t *testing.T) {
	for _, tt := range []struct {
		name    string
		status  int
		body    string
		wantErr string
	}{
		{"keeps the API's message", http.StatusNotFound, `{"error":"machine not found"}`, "machine not found"},
		{"describes a body that is not JSON", http.StatusBadGateway, "bad gateway", "the Machines API returned status 502: bad gateway"},
		{"names the status of an empty body", http.StatusForbidden, "", "the Machines API returned status 403: Forbidden"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client, _ := versionsServer(t, tt.status, tt.body)

			_, err := ListMachineVersions(t.Context(), client, "my-app", "148e272a432968")
			require.EqualError(t, err, tt.wantErr)

			var flapsErr *flaps.FlapsError
			require.True(t, errors.As(err, &flapsErr))
			require.Equal(t, tt.status, flapsErr.ResponseStatusCode)
			require.Equal(t, "req-1", flapsErr.FlyRequestId)
		})
	}

	t.Run("is a not-found error", func(t *testing.T) {
		client, _ := versionsServer(t, http.StatusNotFound, `{"error":"machine not found"}`)
		_, err := ListMachineVersions(t.Context(), client, "my-app", "148e272a432968")
		require.ErrorIs(t, err, flaps.ErrFlapsNotFound)
	})

	t.Run("reads as an authorization error", func(t *testing.T) {
		client, _ := versionsServer(t, http.StatusUnauthorized, `{"error":"unauthorized"}`)
		_, err := ListMachineVersions(t.Context(), client, "my-app", "148e272a432968")
		require.True(t, IsAuthorizationError(err))
	})
}

func TestListMachineVersionsRejectsDotSegments(t *testing.T) {
	client, requests := versionsServer(t, http.StatusOK, `[]`)

	for _, id := range []string{"", ".", ".."} {
		_, err := ListMachineVersions(t.Context(), client, "my-app", id)
		require.Error(t, err, "machine ID %q", id)
	}
	require.Empty(t, *requests)
}
