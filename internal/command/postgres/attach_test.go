package postgres

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flapsutil"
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

// attachTestLeader is a fake postgres leader: it answers the flypg
// endpoints runAttachCluster uses and records the order of the mutating
// calls, so tests can assert the attachment is registered last.
type attachTestLeader struct {
	mu                 sync.Mutex
	events             []string
	failCreateDatabase bool
	failCreateUser     bool
}

func (l *attachTestLeader) handler(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/commands/databases/my_app", "/commands/users/my_app":
		// The database and user don't exist yet.
		http.NotFound(w, r)
	case "/commands/databases/create":
		l.record("database-create")
		if l.failCreateDatabase {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	case "/commands/users/create":
		l.record("user-create")
		if l.failCreateUser {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	default:
		http.NotFound(w, r)
	}
}

func (l *attachTestLeader) record(event string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, event)
}

func (l *attachTestLeader) recorded() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

func runAttachClusterWithMocks(t *testing.T, leader *attachTestLeader) ([]string, error) {
	t.Helper()

	dir := t.TempDir()
	t.Chdir(dir) // the config lock file lands in the working directory under tests
	previous := viper.Get(flyctl.ConfigAppSecretsMinvers)
	t.Cleanup(func() { viper.Set(flyctl.ConfigAppSecretsMinvers, previous) })
	viper.Set(flyctl.ConfigAppSecretsMinvers, config.AppSecretsMinvers{})

	srv := httptest.NewServer(http.HandlerFunc(leader.handler))
	t.Cleanup(srv.Close)

	ios, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), ios)
	ctx = agent.DialerWithContext(ctx, testDialer{addr: srv.Listener.Addr().String()})
	ctx = state.WithConfigDirectory(ctx, dir)
	ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
		AttachPostgresClusterFunc: func(context.Context, fly.AttachPostgresClusterInput) (*fly.AttachPostgresClusterPayload, error) {
			leader.record("attach")
			return &fly.AttachPostgresClusterPayload{}, nil
		},
	})
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		ListAppSecretsFunc: func(context.Context, string, *uint64, bool) ([]fly.AppSecret, error) {
			return nil, nil
		},
		UpdateAppSecretsFunc: func(context.Context, string, map[string]*string) (*fly.UpdateAppSecretsResp, error) {
			leader.record("secret-update")
			return &fly.UpdateAppSecretsResp{Version: 1}, nil
		},
	})

	err := runAttachCluster(ctx, "fdaa::2", AttachParams{AppName: "my-app", PgAppName: "my-app-db"}, nil)
	return leader.recorded(), err
}

func TestRunAttachClusterRegistersAttachmentLast(t *testing.T) {
	leader := &attachTestLeader{}
	events, err := runAttachClusterWithMocks(t, leader)

	require.NoError(t, err)
	assert.Equal(t, []string{"database-create", "user-create", "secret-update", "attach"}, events)
}

func TestRunAttachClusterDatabaseCreateFailureRegistersNothing(t *testing.T) {
	leader := &attachTestLeader{failCreateDatabase: true}
	events, err := runAttachClusterWithMocks(t, leader)

	require.Error(t, err)
	assert.NotContains(t, events, "attach")
}

func TestRunAttachClusterUserCreateFailureRegistersNothing(t *testing.T) {
	leader := &attachTestLeader{failCreateUser: true}
	events, err := runAttachClusterWithMocks(t, leader)

	require.Error(t, err)
	assert.NotContains(t, events, "attach")
}
