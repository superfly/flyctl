package wg

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Ensure an actual rejected upgrade retains its numeric status without requiring headers or body parsing.
func TestWebsocketHandshakeStatus(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Private", "private response header")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("private response body"))
	}))
	t.Cleanup(server.Close)
	_, err := dialGatewayWebsocket(t.Context(), t.Context(), strings.TrimPrefix(server.URL, "https://"), "", false, "")
	require.Error(t, err)
	var status interface{ HTTPStatusCode() int }
	require.ErrorAs(t, err, &status)
	require.Equal(t, http.StatusForbidden, status.HTTPStatusCode())
}
