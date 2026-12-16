package flypg

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
)

func TestPostgresConsulRegion(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string
			Variables map[string]string
		}
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) {
			return
		}
		query := strings.Join(strings.Fields(req.Query), "")
		assert.Contains(t, query, "enablePostgresConsul(input:{appId:$appName,region:$region})")
		assert.Equal(t, "my-pg", req.Variables["appName"])
		region := req.Variables["region"]
		fmt.Fprintf(w, `{"data":{"enablePostgresConsul":{"consulUrl":"https://%s.example.org/"}}}`, region)
	}))
	defer server.Close()
	l := NewLauncher(fly.NewClientFromOptions(fly.ClientOptions{BaseURL: server.URL}))
	for _, region := range []string{"nrt", "sin"} {
		url, err := l.generateConsulURL(t.Context(), &CreateClusterInput{AppName: "my-pg", Region: region})
		require.NoError(t, err)
		assert.Equal(t, "https://"+region+".example.org/", url)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := l.generateConsulURL(ctx, &CreateClusterInput{AppName: "my-pg", Region: "nrt"})
	require.ErrorIs(t, err, context.Canceled)
}

func TestPostgresConsulErrors(t *testing.T) {
	for _, tc := range []struct {
		status     int
		body, want string
	}{
		{200, `{"data":{"enablePostgresConsul":null}}`, "missing Consul URL"},
		{504, "gateway timeout", "server returned a non-200 status code: 504"},
		{200, `{"errors":[{"message":"Timeout on EnablePostgresConsul.consulUrl","path":["enablePostgresConsul","consulUrl"]}]}`, "Timeout on EnablePostgresConsul.consulUrl"},
		{200, `{"errors":[{"message":"not authorized"}]}`, "not authorized"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			l := NewLauncher(fly.NewClientFromOptions(fly.ClientOptions{BaseURL: server.URL}))
			config := &CreateClusterInput{AppName: "my-pg", Region: "nrt"}
			_, err := l.generateConsulURL(t.Context(), config)
			require.EqualError(t, err, "failed to run enable_postgres_consul: "+tc.want)
		})
	}
}
