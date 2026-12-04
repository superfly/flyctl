package v1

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

	// Create a mock token
	token := &tokens.Tokens{}
	ctx = config.NewContext(ctx, &config.Config{
		Tokens: token,
	})

	inner, err := uiex.NewWithOptions(ctx, uiex.NewClientOpts{
		BaseURL: baseURL,
	})
	if err != nil {
		return nil, nil, err
	}

	client := &Client{
		Client: inner,
	}

	return client, ctx, nil
}

func TestListDatabases_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("expected GET request, got %s", r.Method)
		}
		if r.URL.Path != "/api/v1/postgres/test-cluster-id/databases" {
			t.Errorf("expected path /api/v1/postgres/test-cluster-id/databases, got %s", r.URL.Path)
		}

		response := ListDatabasesResponse{
			Data: []Database{
				{Name: "db1"},
				{Name: "db2"},
				{Name: "db3"},
			},
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(response)
	}))
	defer server.Close()

	client, ctx, err := setupTestClient(server)
	if err != nil {
		t.Fatalf("failed to setup test client: %v", err)
	}

	response, err := client.ListDatabases(ctx, "test-cluster-id")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(response.Data) != 3 {
		t.Errorf("expected 3 databases, got %d", len(response.Data))
	}

	expectedNames := []string{"db1", "db2", "db3"}
	for i, db := range response.Data {
		if db.Name != expectedNames[i] {
			t.Errorf("expected database name %s, got %s", expectedNames[i], db.Name)
		}
	}
}

func TestListDatabases_NotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	client, ctx, err := setupTestClient(server)
	if err != nil {
		t.Fatalf("failed to setup test client: %v", err)
	}

	_, err = client.ListDatabases(ctx, "non-existent-cluster")
	if err == nil {
		t.Fatal("expected error for non-existent cluster")
	}

	if err.Error() != "cluster non-existent-cluster not found" {
		t.Errorf("expected 'cluster non-existent-cluster not found', got %s", err.Error())
	}
}

func TestListDatabases_Forbidden(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()

	client, ctx, err := setupTestClient(server)
	if err != nil {
		t.Fatalf("failed to setup test client: %v", err)
	}

	_, err = client.ListDatabases(ctx, "test-cluster-id")
	if err == nil {
		t.Fatal("expected error for forbidden access")
	}

	expectedError := "access denied: you don't have permission to list databases for cluster test-cluster-id"
	if err.Error() != expectedError {
		t.Errorf("expected '%s', got %s", expectedError, err.Error())
	}
}

func TestCreateDatabase_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST request, got %s", r.Method)
		}
		if r.URL.Path != "/api/v1/postgres/test-cluster-id/databases" {
			t.Errorf("expected path /api/v1/postgres/test-cluster-id/databases, got %s", r.URL.Path)
		}

		var input CreateDatabaseInput
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Errorf("failed to decode request body: %v", err)
		}

		if input.Name != "newdb" {
			t.Errorf("expected database name 'newdb', got %s", input.Name)
		}

		response := CreateDatabaseResponse{
			Data: Database{Name: "newdb"},
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(response)
	}))
	defer server.Close()

	client, ctx, err := setupTestClient(server)
	if err != nil {
		t.Fatalf("failed to setup test client: %v", err)
	}

	input := CreateDatabaseInput{Name: "newdb"}
	response, err := client.CreateDatabase(ctx, "test-cluster-id", input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if response.Data.Name != "newdb" {
		t.Errorf("expected database name 'newdb', got %s", response.Data.Name)
	}
}

func TestCreateDatabase_NotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	client, ctx, err := setupTestClient(server)
	if err != nil {
		t.Fatalf("failed to setup test client: %v", err)
	}

	input := CreateDatabaseInput{Name: "newdb"}
	_, err = client.CreateDatabase(ctx, "non-existent-cluster", input)
	if err == nil {
		t.Fatal("expected error for non-existent cluster")
	}

	if err.Error() != "cluster non-existent-cluster not found" {
		t.Errorf("expected 'cluster non-existent-cluster not found', got %s", err.Error())
	}
}

func TestCreateDatabase_Forbidden(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()

	client, ctx, err := setupTestClient(server)
	if err != nil {
		t.Fatalf("failed to setup test client: %v", err)
	}

	input := CreateDatabaseInput{Name: "newdb"}
	_, err = client.CreateDatabase(ctx, "test-cluster-id", input)
	if err == nil {
		t.Fatal("expected error for forbidden access")
	}

	expectedError := "access denied: you don't have permission to create databases for cluster test-cluster-id"
	if err.Error() != expectedError {
		t.Errorf("expected '%s', got %s", expectedError, err.Error())
	}
}

func TestCreateDatabase_EmptyName(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input CreateDatabaseInput
		json.NewDecoder(r.Body).Decode(&input)

		if input.Name == "" {
			w.WriteHeader(http.StatusBadRequest)

			return
		}

		response := CreateDatabaseResponse{
			Data: Database(input),
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(response)
	}))
	defer server.Close()

	client, ctx, err := setupTestClient(server)
	if err != nil {
		t.Fatalf("failed to setup test client: %v", err)
	}

	input := CreateDatabaseInput{Name: ""}
	_, err = client.CreateDatabase(ctx, "test-cluster-id", input)
	// The server returns 400, which will be handled as a default error
	if err == nil {
		t.Fatal("expected error for empty database name")
	}
}

// TestRestoreManagedClusterBackup_NamePayload asserts the wire format of the
// optional destination name: omitted entirely when unset, so an older ui-ex
// deployment sees exactly the payload it saw before this flag existed.
func TestRestoreManagedClusterBackup_NamePayload(t *testing.T) {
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
				if r.URL.Path != "/api/v1/postgres/test-cluster-id/restore" {
					t.Errorf("expected path /api/v1/postgres/test-cluster-id/restore, got %s", r.URL.Path)
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("failed to decode request body: %v", err)
				}

				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(RestoreManagedClusterBackupResponse{})
			}))
			defer server.Close()

			client, ctx, err := setupTestClient(server)
			if err != nil {
				t.Fatalf("failed to setup test client: %v", err)
			}

			_, err = client.RestoreManagedClusterBackup(ctx, "test-cluster-id", RestoreManagedClusterBackupInput{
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

func TestCreateUser_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST request, got %s", r.Method)
		}
		if r.URL.Path != "/api/v1/postgres/test-cluster-id/users" {
			t.Errorf("expected path /api/v1/postgres/test-cluster-id/users, got %s", r.URL.Path)
		}

		var input CreateUserInput
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Errorf("failed to decode request body: %v", err)
		}
		if input.UserName != "newuser" || input.DbName != "mydb" {
			t.Errorf("unexpected input: %+v", input)
		}

		response := CreateUserResponse{
			ConnectionUri: "postgres://newuser:pass@host/mydb",
			Ok:            true,
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(response)
	}))
	defer server.Close()

	client, ctx, err := setupTestClient(server)
	if err != nil {
		t.Fatalf("failed to setup test client: %v", err)
	}

	res, err := client.CreateUser(ctx, "test-cluster-id", CreateUserInput{
		UserName: "newuser",
		DbName:   "mydb",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.Ok || res.ConnectionUri != "postgres://newuser:pass@host/mydb" {
		t.Errorf("unexpected response: %+v", res)
	}
}

func TestCreateUser_NonJSONErrorPreservesStatusAndClusterID(t *testing.T) {
	proxyHTML := "<html><body>502 Bad Gateway</body></html>"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusBadGateway)
		w.Write([]byte(proxyHTML))
	}))
	defer server.Close()

	client, ctx, err := setupTestClient(server)
	if err != nil {
		t.Fatalf("failed to setup test client: %v", err)
	}

	_, err = client.CreateUser(ctx, "cluster-xyz-123", CreateUserInput{
		UserName: "alice",
		DbName:   "db1",
	})
	if err == nil {
		t.Fatal("expected error for 502 response, got nil")
	}

	expectedError := "the API returned status 502 for cluster cluster-xyz-123: " + proxyHTML +
		"; the user may have been created anyway, so run `fly mpg users list cluster-xyz-123` before retrying"
	if err.Error() != expectedError {
		t.Errorf("expected error %q, got %q", expectedError, err.Error())
	}
}

func TestCreateUser_JSONErrorDetail(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"ok":false,"errors":{"detail":"user already exists"}}`))
	}))
	defer server.Close()

	client, ctx, err := setupTestClient(server)
	if err != nil {
		t.Fatalf("failed to setup test client: %v", err)
	}

	_, err = client.CreateUser(ctx, "cluster-xyz-123", CreateUserInput{
		UserName: "alice",
		DbName:   "db1",
	})
	if err == nil {
		t.Fatal("expected error for 400 response, got nil")
	}

	expectedError := "the API returned status 400 for cluster cluster-xyz-123: user already exists"
	if err.Error() != expectedError {
		t.Errorf("expected error %q, got %q", expectedError, err.Error())
	}
}

func TestCreateUser_SuccessStatusBodies(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		wantErr string
	}{
		{"200 ok", http.StatusOK, `{"ok":true,"connection_uri":"postgres://a@h/db"}`, ""},
		{"201 not ok with detail", http.StatusCreated, `{"ok":false,"errors":{"detail":"role does not exist"}}`,
			"cluster cluster-xyz-123 did not create the user: role does not exist"},
		{"201 not ok without detail", http.StatusCreated, `{"ok":false}`,
			"cluster cluster-xyz-123 did not create the user and gave no reason"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			}))
			defer server.Close()

			client, ctx, err := setupTestClient(server)
			if err != nil {
				t.Fatalf("failed to setup test client: %v", err)
			}

			_, err = client.CreateUser(ctx, "cluster-xyz-123", CreateUserInput{UserName: "alice", DbName: "db1"})
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}

				return
			}
			if err == nil || err.Error() != tc.wantErr {
				t.Errorf("expected error %q, got %v", tc.wantErr, err)
			}
		})
	}
}

// A 2xx that names no user isn't reported as success: attach would fall back
// to the cluster's default credentials. The user may exist, so say how to
// check.
func TestCreateUserWithRole_NoNameIsAnError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"ok":true,"connection_uri":"postgres://u:p@h/db"}`))
	}))
	defer server.Close()

	client, ctx, err := setupTestClient(server)
	if err != nil {
		t.Fatalf("failed to setup test client: %v", err)
	}

	_, err = client.CreateUserWithRole(ctx, "c-1", CreateUserWithRoleInput{})
	want := "the API returned status 201 for cluster c-1 but no user: the response named no user" +
		"; the user may have been created anyway, so run `fly mpg users list c-1` before retrying"
	if err == nil || err.Error() != want {
		t.Errorf("expected error %q, got %v", want, err)
	}
}

// fly mpg users create and fly mpg attach call CreateUserWithRole, so its
// errors are the ones users see.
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
			name:   "success with an error body and no user",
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

			_, err = client.CreateUserWithRole(ctx, "c-1", CreateUserWithRoleInput{UserName: "alice", Role: "writer"})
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

	if _, err := client.CreateUserWithRole(ctx, "c-1", CreateUserWithRoleInput{UserName: "alice", Role: "writer"}); err == nil {
		t.Fatal("expected an error")
	}
	if hits != 1 {
		t.Errorf("server got %d requests, want 1", hits)
	}
}

func TestCreateUser_NotRetried(t *testing.T) {
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	client, ctx, err := setupTestClient(server)
	if err != nil {
		t.Fatalf("failed to setup test client: %v", err)
	}

	if _, err := client.CreateUser(ctx, "c-1", CreateUserInput{UserName: "alice", DbName: "db1"}); err == nil {
		t.Fatal("expected an error")
	}
	if hits != 1 {
		t.Errorf("server got %d requests, want 1", hits)
	}
}
