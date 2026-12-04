package v2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/iostreams"
)

func setupTestClient(server *httptest.Server) (*Client, context.Context, error) {
	baseURL, err := url.Parse(server.URL)
	if err != nil {
		return nil, nil, err
	}

	ctx := context.Background()
	ios, _, _, _ := iostreams.Test()
	ctx = iostreams.NewContext(ctx, ios)

	ctx = config.NewContext(ctx, &config.Config{
		Tokens: &tokens.Tokens{},
	})

	client, err := NewClientWithOptions(ctx, uiex.NewClientOpts{BaseURL: baseURL})
	if err != nil {
		return nil, nil, err
	}

	return client, ctx, nil
}

// TestRestoreClusterBackup_NamePayload asserts the wire format of the optional
// destination name: omitted entirely when unset, so an older ui-ex deployment
// sees exactly the payload it saw before this flag existed.
func TestRestoreClusterBackup_NamePayload(t *testing.T) {
	tests := []struct {
		desc     string
		name     string
		wantName any
	}{
		{desc: "unset name is omitted", name: "", wantName: nil},
		{desc: "explicit name is sent", name: "my-restore", wantName: "my-restore"},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			var body map[string]any

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					t.Errorf("expected POST request, got %s", r.Method)
				}
				if r.URL.Path != "/api/v1/postgresv2/test-cluster-id/restore" {
					t.Errorf("expected path /api/v1/postgresv2/test-cluster-id/restore, got %s", r.URL.Path)
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("failed to decode request body: %v", err)
				}

				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(RestoreClusterBackupResponse{})
			}))
			defer server.Close()

			client, ctx, err := setupTestClient(server)
			if err != nil {
				t.Fatalf("failed to setup test client: %v", err)
			}

			_, err = client.RestoreClusterBackup(ctx, "test-cluster-id", RestoreClusterBackupInput{
				BackupId: "backup-1",
				Name:     tt.name,
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if got := body["backup_id"]; got != "backup-1" {
				t.Errorf("expected backup_id backup-1, got %v", got)
			}

			got, present := body["name"]
			if tt.wantName == nil {
				if present {
					t.Errorf("expected name to be omitted, got %v", got)
				}
			} else if got != tt.wantName {
				t.Errorf("expected name %v, got %v", tt.wantName, got)
			}
		})
	}
}

// The API answers 2xx only on success, with pg-admin's user as data
// ({"username", "password", "role"}) or {} when pg-admin sent no body. Neither
// has "name", so the user comes from "username" or the request.
func TestCreateUserWithRole_ServerSuccessShapes(t *testing.T) {
	cases := []struct {
		name string
		body string
		want User
	}{
		{"pg-admin user", `{"data":{"username":"alice","password":"pw","role":"MANAGED_ROLE_WRITER"}}`, User{Name: "alice", Role: "writer"}},
		{"empty data", `{"data":{}}`, User{Name: "alice", Role: "writer"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte(tc.body))
			}))
			defer server.Close()

			client, ctx, err := setupTestClient(server)
			if err != nil {
				t.Fatalf("failed to setup test client: %v", err)
			}

			res, err := client.CreateUserWithRole(ctx, "c-1", CreateUserWithRoleInput{Username: "alice", Role: "writer"})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.Data != tc.want {
				t.Errorf("got %+v, want %+v", res.Data, tc.want)
			}
		})
	}
}

// fly mpg users create and fly mpg attach fall back to CreateUserWithRole
// when the public Machines API returns 404.
func TestCreateUserWithRole_UnexpectedResponses(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{
			name:   "proxy HTML page",
			status: http.StatusBadGateway,
			body:   "<html>\n<body>502 Bad Gateway</body>\n</html>\n",
			want: "the API returned status 502 for cluster c-1: <html> <body>502 Bad Gateway</body> </html>" +
				"; the user may have been created anyway, so run `fly mpg users list c-1` before retrying",
		},
		{
			name:   "empty server error",
			status: http.StatusServiceUnavailable,
			want: "the API returned status 503 for cluster c-1: Service Unavailable" +
				"; the user may have been created anyway, so run `fly mpg users list c-1` before retrying",
		},
		{
			name:   "client error with JSON body",
			status: http.StatusUnprocessableEntity,
			body:   `{"errors":{"detail":"username is invalid"}}`,
			want:   "the API returned status 422 for cluster c-1: username is invalid",
		},
		{
			name:   "credentials in a JSON body are redacted",
			status: http.StatusConflict,
			body:   `{"connection_uri":"postgres://u:secret@host/db"}`,
			want:   `the API returned status 409 for cluster c-1: {"connection_uri":"postgres://u:REDACTED@host/db"}`,
		},
		{
			name:   "success with an error body from a proxy",
			status: http.StatusCreated,
			body:   `{"errors":{"detail":"role does not exist"}}`,
			want: "the API returned status 201 for cluster c-1 but no user: role does not exist" +
				"; the user may have been created anyway, so run `fly mpg users list c-1` before retrying",
		},
		{
			name:   "success that isn't JSON",
			status: http.StatusOK,
			body:   "<html>oops</html>",
			want: "could not decode the API response for cluster c-1 (status 200): invalid character '<' looking for beginning of value" +
				"; the user may have been created anyway, so run `fly mpg users list c-1` before retrying",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			}))
			defer server.Close()

			client, ctx, err := setupTestClient(server)
			if err != nil {
				t.Fatalf("failed to setup test client: %v", err)
			}

			_, err = client.CreateUserWithRole(ctx, "c-1", CreateUserWithRoleInput{Username: "alice", Role: "writer"})
			if err == nil {
				t.Fatal("expected an error")
			}
			if err.Error() != tc.want {
				t.Errorf("error:\n got %q\nwant %q", err.Error(), tc.want)
			}
		})
	}
}

// Creating a user isn't idempotent, so a 502 or 503 must not be retried: if
// the first try created the user, the retry fails with "already exists".
func TestCreateUserWithRole_NotRetried(t *testing.T) {
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer server.Close()

	client, ctx, err := setupTestClient(server)
	if err != nil {
		t.Fatalf("failed to setup test client: %v", err)
	}

	if _, err := client.CreateUserWithRole(ctx, "c-1", CreateUserWithRoleInput{Username: "alice", Role: "writer"}); err == nil {
		t.Fatal("expected an error")
	}
	if hits != 1 {
		t.Errorf("server got %d requests, want 1", hits)
	}
}
