package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/flypg"
	"github.com/superfly/flyctl/internal/appsecrets"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/wg"
)

// testDialer sends every connection to addr, standing in for the WireGuard
// tunnel to the postgres leader.
type testDialer struct{ addr string }

func (testDialer) State() *wg.WireGuardState { return nil }
func (testDialer) Config() *wg.Config        { return nil }

func (d testDialer) DialContext(ctx context.Context, network, _ string) (net.Conn, error) {
	var dialer net.Dialer
	return dialer.DialContext(ctx, network, d.addr)
}

func TestMachineAttachClusterWithoutMachines(t *testing.T) {
	ctx := flapsutil.NewContextWithClient(t.Context(), &mock.FlapsClient{
		ListFunc: func(_ context.Context, name, _ string) ([]*fly.Machine, error) {
			require.Equal(t, "db", name)
			return nil, nil
		},
	})
	err := machineAttachCluster(ctx, AttachParams{AppName: "consumer", PgAppName: "db"}, nil)
	require.ErrorContains(t, err, "no active machines found")
	require.Contains(t, flyerr.GetErrorSuggestion(err), "fly machines list -a db")
}

func TestRunAttachClusterExistingDatabaseWhenNotInteractive(t *testing.T) {
	// The leader reports that the consuming app's database already exists.
	leader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/commands/databases/my_app" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"result":{"name":"my_app"}}`)
	}))
	defer leader.Close()

	ios, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), ios)
	ctx = agent.DialerWithContext(ctx, testDialer{addr: leader.Listener.Addr().String()})
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		ListAppSecretsFunc: func(context.Context, string, *uint64, bool) ([]fly.AppSecret, error) {
			return nil, nil
		},
	})

	err := runAttachCluster(ctx, "fdaa::2", AttachParams{AppName: "my-app", PgAppName: "my-app-db"}, nil)

	require.ErrorIs(t, err, prompt.ErrNonInteractive)
	assert.Contains(t, err.Error(), "--yes")
}

func TestAttachClusterRejectsDifferentOrganizations(t *testing.T) {
	ctx := flapsutil.NewContextWithClient(t.Context(), &mock.FlapsClient{
		GetAppFunc: func(_ context.Context, name string) (*flaps.App, error) {
			if name == "my-app-db" {
				return &flaps.App{Name: name, AppRole: flapsutil.PostgresAppRole, Organization: flaps.AppOrganizationInfo{InternalNumericID: 1}}, nil
			}
			return &flaps.App{Name: name, Organization: flaps.AppOrganizationInfo{InternalNumericID: 2}}, nil
		},
	})
	err := AttachCluster(ctx, AttachParams{AppName: "my-app", PgAppName: "my-app-db"})
	require.ErrorContains(t, err, "same organization")
}

// attachTestLeader serves the Postgres and create-only secrets endpoints.
// Record every mutation, including unexpected attempts to undo a write.
type attachTestLeader struct {
	mu            sync.Mutex
	events        []string
	fail          string
	password      string
	secretCreated bool
}

func (l *attachTestLeader) handler(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch r.URL.Path {
	case "/commands/databases/my_app", "/commands/users/my_app":
		if l.fail == "user" && l.password != "" && r.URL.Path == "/commands/users/my_app" {
			// A concurrent attach won the race to create the user.
			fmt.Fprint(w, `{"result":{"username":"my_app"}}`)
			return
		}
		http.NotFound(w, r)
	case "/graphql":
		var req struct {
			OperationName string
			Query         string
			Variables     map[string]any
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if req.OperationName == "ValidatePostgresAttach" {
			l.events = append(l.events, "validate")
			if req.Variables["appId"] != "my-app" || req.Variables["postgresClusterAppId"] != "my-app-db" ||
				!strings.Contains(req.Query, "dryRun:true") {
				http.Error(w, "wrong attach check", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch l.fail {
			case "denied":
				fmt.Fprint(w, `{"errors":[{"message":"not authorized"}],"data":{"attachPostgresCluster":null}}`)
			case "old server":
				fmt.Fprint(w, `{"errors":[{"message":"unknown argument dryRun"}]}`)
			case "missing confirmation":
				fmt.Fprint(w, `{"data":{"attachPostgresCluster":null}}`)
			default:
				fmt.Fprint(w, `{"data":{"attachPostgresCluster":{"dryRun":true}}}`)
			}

			return
		}
		// Simulate a committed write whose response failed. A retry would
		// create a duplicate attachment.
		l.events = append(l.events, "attach")
		w.WriteHeader(http.StatusServiceUnavailable)
	case "/commands/databases/create":
		l.events = append(l.events, "database-create")
		if l.fail == "database" {
			http.Error(w, "boom", http.StatusBadRequest)
		}
	case "/commands/users/create":
		l.events = append(l.events, "user-create")
		var user flypg.CreateUserRequest
		if err := json.NewDecoder(r.Body).Decode(&user); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		l.password = user.Password
		if l.fail == "user" {
			http.Error(w, "duplicate "+user.Password, http.StatusConflict)
		}
	case "/v1/apps/my-app/secrets/DATABASE_URL/create", "/v1/apps/my-app/secrets/DB2URL/create":
		if (l.fail == "custom key") != (r.URL.Path == "/v1/apps/my-app/secrets/DB2URL/create") {
			http.Error(w, "wrong key", http.StatusBadRequest)
			return
		}
		l.events = append(l.events, "secret-create")
		var body fly.SetAppSecretRequest
		want := "postgres://my_app:" + l.password + "@top2.nearest.of.my-app-db.internal:5432/my_app?sslmode=disable"
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&body) != nil || l.password == "" || body.Value != want {
			http.Error(w, "wrong secret request", http.StatusBadRequest)
			return
		}
		switch l.fail {
		case "conflict":
			http.Error(w, body.Value, http.StatusConflict)
		case "unavailable":
			http.Error(w, body.Value, http.StatusServiceUnavailable)
		case "missing route":
			http.NotFound(w, r)
		case "method not allowed":
			w.WriteHeader(http.StatusMethodNotAllowed)
		case "missing app":
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintf(w, `{"error":%q}`, body.Value)
		case "unconfirmed":
			// A 2xx response alone doesn't confirm the secret was created.
			w.WriteHeader(http.StatusAccepted)
			fmt.Fprint(w, body.Value)
		case "empty success":
			w.WriteHeader(http.StatusNoContent)
		default:
			l.secretCreated = true
			w.WriteHeader(http.StatusCreated)
			if l.fail != "missing version" {
				fmt.Fprint(w, `{"version":7}`)
			}
		}
	default:
		l.events = append(l.events, r.Method+" "+r.URL.Path)
		http.NotFound(w, r)
	}
}

func (l *attachTestLeader) record(event string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, event)
}

func (l *attachTestLeader) recorded() ([]string, string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return append([]string(nil), l.events...), l.password
}

func runAttachClusterWithMocks(t *testing.T, leader *attachTestLeader) ([]string, string, error) {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	previous := viper.Get(flyctl.ConfigAppSecretsMinvers)
	t.Cleanup(func() { viper.Set(flyctl.ConfigAppSecretsMinvers, previous) })
	viper.Set(flyctl.ConfigAppSecretsMinvers, config.AppSecretsMinvers{})
	if leader.fail == "version save" {
		file := filepath.Join(dir, "file")
		require.NoError(t, os.WriteFile(file, nil, 0o600))
		dir = filepath.Join(file, "config")
	}

	srv := httptest.NewServer(http.HandlerFunc(leader.handler))
	t.Cleanup(srv.Close)
	t.Setenv("FLY_FLAPS_BASE_URL", srv.URL)
	fc, err := flaps.NewWithOptions(t.Context(), flaps.NewClientOpts{Tokens: tokens.Parse("FlyV1 fake")})
	require.NoError(t, err)

	ios, _, out, errOut := iostreams.Test()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx = iostreams.NewContext(ctx, ios)
	ctx = agent.DialerWithContext(ctx, testDialer{addr: srv.Listener.Addr().String()})
	ctx = state.WithConfigDirectory(ctx, dir)
	c := fly.NewClientFromOptions(fly.ClientOptions{BaseURL: srv.URL, AccessToken: "FlyV1 fake"})
	ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
		GenqClientFunc: c.GenqClient,
		ListPostgresClusterAttachmentsFunc: func(_ context.Context, app, pg string) ([]*fly.PostgresClusterAttachment, error) {
			require.Equal(t, "my-app", app)
			require.Equal(t, "my-app-db", pg)
			if leader.fail == "incomplete" {
				return []*fly.PostgresClusterAttachment{nil}, nil
			}
			if leader.fail == "duplicate" {
				return []*fly.PostgresClusterAttachment{{DatabaseUser: "my_app"}}, nil
			}
			if leader.fail == "key in use" {
				return []*fly.PostgresClusterAttachment{{DatabaseUser: "other", EnvironmentVariableName: "DATABASE_URL"}}, nil
			}

			return nil, nil
		},
		AttachPostgresClusterFunc: func(ctx context.Context, in fly.AttachPostgresClusterInput) (*fly.AttachPostgresClusterPayload, error) {
			if leader.fail == "registration unavailable" {
				return c.AttachPostgresCluster(ctx, in)
			}
			leader.record("attach")
			require.True(t, in.ManualEntry)
			require.Equal(t, "my_app", *in.DatabaseUser)
			if leader.fail == "custom key" {
				require.Equal(t, "db2url", *in.VariableName)
				return &fly.AttachPostgresClusterPayload{EnvironmentVariableName: "DB2URL"}, nil
			}
			require.Equal(t, "database_url", *in.VariableName)
			switch leader.fail {
			case "wrong key":
				return &fly.AttachPostgresClusterPayload{EnvironmentVariableName: "OTHER_URL"}, nil
			case "empty response":
				return nil, nil
			case "registration":
				return nil, errors.New("lost reply")
			case "cancel":
				cancel()
				return nil, context.Canceled
			}

			return &fly.AttachPostgresClusterPayload{EnvironmentVariableName: "DATABASE_URL"}, nil
		},
	})
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		ListAppSecretsFunc: func(context.Context, string, *uint64, bool) ([]fly.AppSecret, error) {
			leader.mu.Lock()
			defer leader.mu.Unlock()
			if leader.secretCreated {
				return []fly.AppSecret{{Name: "DATABASE_URL"}}, nil
			}

			return nil, nil
		},
		NewRequestFunc: fc.NewRequest,
	})

	params := AttachParams{AppName: "my-app", PgAppName: "my-app-db"}
	if leader.fail == "custom key" {
		params.VariableName = "DB2URL"
	}
	if leader.fail == "name" {
		params.VariableName = "readUrl"
	}
	err = runAttachCluster(ctx, "fdaa::2", params, nil)
	if leader.fail == "cancel" {
		require.ErrorIs(t, err, context.Canceled)
		assert.Contains(t, errOut.String(), "Kept database")
	}
	events, password := leader.recorded()
	output := out.String() + errOut.String() + fmt.Sprint(err)
	assert.NotContains(t, output, "postgres://")
	if password != "" {
		assert.NotContains(t, output, password)
	}

	return events, output, err
}

func TestRunAttachClusterRegistersAttachmentLast(t *testing.T) {
	events, output, err := runAttachClusterWithMocks(t, &attachTestLeader{})
	require.NoError(t, err)
	assert.Equal(t, []string{"validate", "database-create", "user-create", "secret-create", "attach"}, events)
	assert.Contains(t, output, "DATABASE_URL")
	v, err := appsecrets.GetMinvers("my-app")
	require.NoError(t, err)
	require.NotNil(t, v)
	assert.Equal(t, uint64(7), *v)
}

func TestRunAttachClusterKeepsCustomKey(t *testing.T) {
	_, output, err := runAttachClusterWithMocks(t, &attachTestLeader{fail: "custom key"})
	require.NoError(t, err)
	assert.Contains(t, output, "DB2URL")
}

func TestRunAttachClusterFailures(t *testing.T) {
	events := []string{"validate", "database-create", "user-create", "secret-create", "attach"}
	for _, tt := range []struct {
		fail  string
		count int
		want  string
	}{
		{"name", 0, "--variable-name"},
		{"incomplete", 0, "could not read"},
		{"duplicate", 0, "existing attachment"},
		{"key in use", 0, "existing attachment"},
		{"denied", 1, "not authorized"},
		{"old server", 1, "unknown argument dryRun"},
		{"missing confirmation", 1, "did not confirm"},
		{"database", 2, "boom"},
		{"user", 3, "--database-user"},
		{"conflict", 4, "secret already exists"},
		{"unavailable", 4, "503"},
		{"missing route", 4, "create-only secrets are unavailable (HTTP 404)"},
		{"method not allowed", 4, "create-only secrets are unavailable (HTTP 405)"},
		{"missing app", 4, "secret creation returned HTTP 404"},
		{"unconfirmed", 4, "202"},
		{"empty success", 4, "204"},
		{"empty response", 5, "empty registration response"},
		{"wrong key", 5, "different secret name"},
		{"registration", 5, "lost reply"},
		{"registration unavailable", 5, "503"},
		{"cancel", 5, "context canceled"},
	} {
		t.Run(tt.fail, func(t *testing.T) {
			got, output, err := runAttachClusterWithMocks(t, &attachTestLeader{fail: tt.fail})
			require.ErrorContains(t, err, tt.want)
			assert.NotContains(t, output, "is now attached")
			assert.Equal(t, append([]string(nil), events[:tt.count]...), got)
			if tt.count >= 4 && tt.fail != "wrong key" {
				assert.ErrorContains(t, err, "--variable-name")
			}
		})
	}
}

func TestRetryAfterRegistrationErrorKeepsSecret(t *testing.T) {
	leader := &attachTestLeader{fail: "registration"}
	before, _, err := runAttachClusterWithMocks(t, leader)
	require.ErrorContains(t, err, "lost reply")

	after, _, err := runAttachClusterWithMocks(t, leader)
	require.ErrorContains(t, err, "already contains a secret named DATABASE_URL")
	assert.Equal(t, before, after)
}

// A 201 means the secret exists even if its version could not be saved.
func TestRunAttachClusterVersionSaveFailureStillAttaches(t *testing.T) {
	for _, fail := range []string{"version save", "missing version"} {
		t.Run(fail, func(t *testing.T) {
			events, output, err := runAttachClusterWithMocks(t, &attachTestLeader{fail: fail})
			require.NoError(t, err)
			assert.Equal(t, []string{"validate", "database-create", "user-create", "secret-create", "attach"}, events)
			assert.Contains(t, output, "fly secrets sync -a my-app")
		})
	}
}
