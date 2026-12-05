package postgres

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
// endpoints runAttachCluster uses and records the order of the mutating calls,
// along with the secret and attachment calls, so tests can assert what ran and
// what was rolled back.
type attachTestLeader struct {
	mu         sync.Mutex
	events     []string
	userExists bool

	// dbExists makes the database exist before the attach.
	dbExists           bool
	failCreateDatabase bool
	failCreateUser     bool
	// createUserDespiteFailure makes a failing user create still create the
	// user, as after a retried request.
	createUserDespiteFailure bool
	failDeleteUser           bool
	failSetSecret            bool
	failUnsetSecret          bool
	failAttach               bool
	// attachDespiteFailure makes a failing attach still register the
	// attachment, as after a timeout.
	attachDespiteFailure bool
	// cancelAtAttach cancels the attach's context, as Ctrl+C would, when
	// registering the attachment.
	cancelAtAttach bool
	// failVersionSave makes saving the secrets version locally fail after
	// each secrets update.
	failVersionSave bool
}

func (l *attachTestLeader) handler(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()

	switch r.URL.Path {
	case "/commands/databases/my_app":
		if !l.dbExists {
			http.NotFound(w, r)

			return
		}
		fmt.Fprint(w, `{"result":{"name":"my_app"}}`)
	case "/commands/users/my_app":
		if !l.userExists {
			http.NotFound(w, r)

			return
		}
		fmt.Fprint(w, `{"result":{"username":"my_app"}}`)
	case "/commands/databases/create":
		l.reply(w, "database-create", l.failCreateDatabase)
	case "/commands/users/create":
		l.userExists = !l.failCreateUser || l.createUserDespiteFailure
		l.reply(w, "user-create", l.failCreateUser)
	case "/commands/users/delete/my_app":
		l.userExists = l.failDeleteUser
		l.reply(w, "user-delete", l.failDeleteUser)
	default:
		http.NotFound(w, r)
	}
}

// reply records event and answers; l.mu must be held.
func (l *attachTestLeader) reply(w http.ResponseWriter, event string, fail bool) {
	l.events = append(l.events, event)
	if fail {
		http.Error(w, "boom", http.StatusBadRequest)

		return
	}
	w.WriteHeader(http.StatusOK)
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

func runAttachClusterWithMocks(t *testing.T, leader *attachTestLeader) ([]string, string, error) {
	t.Helper()

	dir := t.TempDir()
	t.Chdir(dir) // the config lock file lands in the working directory under tests
	previous := viper.Get(flyctl.ConfigAppSecretsMinvers)
	t.Cleanup(func() { viper.Set(flyctl.ConfigAppSecretsMinvers, previous) })
	viper.Set(flyctl.ConfigAppSecretsMinvers, config.AppSecretsMinvers{})

	configDir := dir
	if leader.failVersionSave {
		// A config directory under a regular file can't be written.
		notADir := filepath.Join(dir, "file")
		require.NoError(t, os.WriteFile(notADir, nil, 0o600))
		configDir = filepath.Join(notADir, "config")
	}

	srv := httptest.NewServer(http.HandlerFunc(leader.handler))
	t.Cleanup(srv.Close)

	ios, _, _, errOut := iostreams.Test()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ctx = iostreams.NewContext(ctx, ios)
	ctx = agent.DialerWithContext(ctx, testDialer{addr: srv.Listener.Addr().String()})
	ctx = state.WithConfigDirectory(ctx, configDir)

	registered := false
	ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
		AttachPostgresClusterFunc: func(context.Context, fly.AttachPostgresClusterInput) (*fly.AttachPostgresClusterPayload, error) {
			leader.record("attach")
			switch {
			case leader.cancelAtAttach:
				cancel()

				return nil, context.Canceled
			case leader.failAttach:
				registered = leader.attachDespiteFailure

				return nil, errors.New("attach boom")
			}
			registered = true

			return &fly.AttachPostgresClusterPayload{}, nil
		},
		ListPostgresClusterAttachmentsFunc: func(ctx context.Context, _, _ string) ([]*fly.PostgresClusterAttachment, error) {
			leader.record("attach-list")
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !registered {
				return nil, nil
			}

			return []*fly.PostgresClusterAttachment{{DatabaseUser: "my_app", EnvironmentVariableName: "DATABASE_URL"}}, nil
		},
	})
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		ListAppSecretsFunc: func(context.Context, string, *uint64, bool) ([]fly.AppSecret, error) {
			return nil, nil
		},
		UpdateAppSecretsFunc: func(ctx context.Context, _ string, update map[string]*string) (*fly.UpdateAppSecretsResp, error) {
			if update["DATABASE_URL"] == nil {
				leader.record("secret-unset")
				if leader.failUnsetSecret {
					return nil, errors.New("unset boom")
				}
			} else {
				leader.record("secret-set")
				if leader.failSetSecret {
					return nil, errors.New("set boom")
				}
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}

			return &fly.UpdateAppSecretsResp{Version: 1}, nil
		},
	})

	err := runAttachCluster(ctx, "fdaa::2", AttachParams{AppName: "my-app", PgAppName: "my-app-db", Force: leader.dbExists}, nil)

	return leader.recorded(), errOut.String(), err
}

func TestRunAttachClusterRegistersAttachmentLast(t *testing.T) {
	events, _, err := runAttachClusterWithMocks(t, &attachTestLeader{})

	require.NoError(t, err)
	assert.Equal(t, []string{"database-create", "user-create", "secret-set", "attach"}, events)
}

// Each failure leaves no attachment, and undoes the user and secret it made,
// since `fly postgres detach` can't find them without an attachment.
func TestRunAttachClusterFailureRollsBack(t *testing.T) {
	keptNote := `database "my_app" was created and kept, so pass --yes`

	for _, tc := range []struct {
		name      string
		leader    *attachTestLeader
		events    []string
		errText   []string
		noErrText []string
	}{
		{
			name:    "database create fails",
			leader:  &attachTestLeader{failCreateDatabase: true},
			events:  []string{"database-create"},
			errText: []string{"boom"},
		},
		{
			name:      "user create fails",
			leader:    &attachTestLeader{failCreateUser: true},
			events:    []string{"database-create", "user-create"},
			errText:   []string{"failed executing create-user", keptNote},
			noErrText: []string{"cleanup failed"},
		},
		{
			name:    "user create fails but creates the user",
			leader:  &attachTestLeader{failCreateUser: true, createUserDespiteFailure: true},
			events:  []string{"database-create", "user-create", "user-delete"},
			errText: []string{"failed executing create-user", keptNote},
		},
		{
			name:    "secret set fails",
			leader:  &attachTestLeader{failSetSecret: true},
			events:  []string{"database-create", "user-create", "secret-set", "secret-unset", "user-delete"},
			errText: []string{"set boom", keptNote},
		},
		{
			name:      "attach fails",
			leader:    &attachTestLeader{failAttach: true},
			events:    []string{"database-create", "user-create", "secret-set", "attach", "attach-list", "secret-unset", "user-delete"},
			errText:   []string{"failed registering attachment: attach boom", keptNote},
			noErrText: []string{"cleanup failed"},
		},
		{
			name:      "attach fails with an existing database",
			leader:    &attachTestLeader{dbExists: true, failAttach: true},
			events:    []string{"user-create", "secret-set", "attach", "attach-list", "secret-unset", "user-delete"},
			errText:   []string{"failed registering attachment"},
			noErrText: []string{"was created and kept"},
		},
		{
			name:   "attach and cleanup fail",
			leader: &attachTestLeader{failAttach: true, failUnsetSecret: true, failDeleteUser: true},
			events: []string{"database-create", "user-create", "secret-set", "attach", "attach-list", "secret-unset", "user-delete"},
			errText: []string{
				"cleanup failed",
				"fly secrets unset DATABASE_URL -a my-app",
				`DROP ROLE "my_app";`,
			},
		},
		{
			// The unset went through remotely, so the secret isn't a leftover.
			name:      "attach fails and saving the secrets version fails",
			leader:    &attachTestLeader{failAttach: true, failVersionSave: true},
			events:    []string{"database-create", "user-create", "secret-set", "attach", "attach-list", "secret-unset", "user-delete"},
			errText:   []string{"failed registering attachment"},
			noErrText: []string{"cleanup failed"},
		},
		{
			name:      "Ctrl+C while registering",
			leader:    &attachTestLeader{cancelAtAttach: true},
			events:    []string{"database-create", "user-create", "secret-set", "attach", "attach-list", "secret-unset", "user-delete"},
			errText:   []string{"failed registering attachment"},
			noErrText: []string{"cleanup failed"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events, _, err := runAttachClusterWithMocks(t, tc.leader)

			require.Error(t, err)
			assert.Equal(t, tc.events, events)
			for _, text := range tc.errText {
				assert.Contains(t, err.Error(), text)
			}
			for _, text := range tc.noErrText {
				assert.NotContains(t, err.Error(), text)
			}
		})
	}
}

// When registering fails but the attachment was registered anyway, nothing is
// rolled back, since that would leave a broken attachment.
func TestRunAttachClusterKeepsAttachmentRegisteredDespiteError(t *testing.T) {
	events, _, err := runAttachClusterWithMocks(t, &attachTestLeader{failAttach: true, attachDespiteFailure: true})

	require.NoError(t, err)
	assert.Equal(t, []string{"database-create", "user-create", "secret-set", "attach", "attach-list"}, events)
}

// When the secret is set but its version can't be saved locally, the
// attachment is still registered, with a warning, and nothing is rolled back.
func TestRunAttachClusterVersionSaveFailureStillAttaches(t *testing.T) {
	events, errOut, err := runAttachClusterWithMocks(t, &attachTestLeader{failVersionSave: true})

	require.NoError(t, err)
	assert.Equal(t, []string{"database-create", "user-create", "secret-set", "attach"}, events)
	assert.Contains(t, errOut, "saving its version locally failed, so the next deploy may not see it")
	assert.Contains(t, errOut, "fly secrets sync -a my-app")
}
