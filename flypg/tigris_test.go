package flypg

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/iostreams"
)

func TestCreateTigrisBucketRetries(t *testing.T) {
	const taken = "Validation failed: Name has already been taken"

	for _, tc := range []struct {
		message string
		status  int
		retry   bool
	}{
		{"service unavailable", http.StatusServiceUnavailable, false},
		{"The add-on provider is unavailable right now. Please try again in a few minutes.", http.StatusOK, false},
		{"The requested bucket maybe recently deleted and unavailable for creation yet.", http.StatusOK, false},
		{"Name has already been taken", http.StatusOK, false},
		{taken, http.StatusBadGateway, false},
		{taken, http.StatusOK, true},
	} {
		t.Run(fmt.Sprintf("%d %s", tc.status, tc.message), func(t *testing.T) {
			var mu sync.Mutex
			var names []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					OperationName string
					Variables     struct{ Input struct{ Name string } }
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					http.Error(w, "bad request", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch req.OperationName {
				case "GetAddOnProvider":
					fmt.Fprint(w, `{"data":{"addOnProvider":{"name":"tigris","internal":true,"selectName":true}}}`)
				case "GetAppWithAddons":
					fmt.Fprint(w, `{"data":{"app":{"id":"app","name":"demo"}}}`)
				case "CreateExtension":
					mu.Lock()
					defer mu.Unlock()
					names = append(names, req.Variables.Input.Name)
					if len(names) == 1 {
						w.WriteHeader(tc.status)
						fmt.Fprintf(w, `{"errors":[{"message":%q,"path":["createAddOn"],"extensions":{"code":"UNPROCESSABLE"}}]}`, tc.message)
						return
					}
					fmt.Fprint(w, `{"data":{"createAddOn":{"addOn":{"name":"demo-postgres-1"}}}}`)
				default:
					t.Errorf("unexpected operation %q", req.OperationName)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()

			streams, _, _, _ := iostreams.Test()
			ctx := iostreams.NewContext(t.Context(), streams)
			ctx = flyutil.NewContextWithClient(ctx, fly.NewClientFromOptions(fly.ClientOptions{BaseURL: server.URL}))
			err := CreateTigrisBucket(ctx, &CreateClusterInput{AppName: "demo", BackupsEnabled: true})
			mu.Lock()
			defer mu.Unlock()
			if tc.retry {
				require.NoError(t, err)
				require.Equal(t, []string{"demo-postgres", "demo-postgres-1"}, names)
			} else {
				require.Equal(t, []string{"demo-postgres"}, names)
				require.ErrorContains(t, err, tc.message)
			}
		})
	}
}
