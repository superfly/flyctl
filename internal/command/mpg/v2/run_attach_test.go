package cmdv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/appsecrets"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/state"
	mpgv2 "github.com/superfly/flyctl/internal/uiex/mpg/v2"
	"github.com/superfly/flyctl/iostreams"
)

// attachTestContext builds a context with iostreams, app name, config directory,
// and a fresh empty flag set that callers populate. The IOStreams returned by
// iostreams.Test() are non-interactive, so RunAttach's interactive prompt
// paths are skipped unless callers opt in.
func attachTestContext(t *testing.T) (context.Context, *bytes.Buffer, *bytes.Buffer, *pflag.FlagSet) {
	t.Helper()
	io, _, stdout, stderr := iostreams.Test()
	configDir := t.TempDir()
	t.Setenv("FLY_CONFIG_DIR", configDir)
	flyctl.InitConfig()
	ctx := iostreams.NewContext(context.Background(), io)
	ctx = appconfig.WithName(ctx, "my-app")
	ctx = appconfig.WithConfig(ctx, &appconfig.Config{})
	ctx = state.WithConfigDirectory(ctx, t.TempDir())
	flags := pflag.NewFlagSet("attach-test", pflag.ContinueOnError)

	return flagctx.NewContext(ctx, flags), stdout, stderr, flags
}

// addAttachFlags adds the username, database, and variable-name flags used by
// RunAttach to fs.
func addAttachFlags(fs *pflag.FlagSet) {
	fs.String("username", "", "")
	fs.String("database", "", "")
	fs.String("variable-name", "", "")
	fs.Bool("hide-connection-string", false, "")
}

// minimalAttachFlapsClient returns a mock FlapsClient with all methods needed
// by RunAttach pre-set to succeed or return safe defaults. Callers override
// specific Func fields as needed.
func minimalAttachFlapsClient(t *testing.T) *mock.FlapsClient {
	t.Helper()

	return &mock.FlapsClient{
		NewRequestFunc: fakeCreateSecretAPI(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"name":"DATABASE_URL","version":7}`)
		}),
		ListManagedPostgresUsersWithSupportFunc: func(_ context.Context, id string) (flaps.ManagedPostgresUserList, error) {
			return flaps.ManagedPostgresUserList{Users: []flaps.ManagedPostgresUser{{Username: "alice", Role: flaps.ManagedPostgresUserRoleWriter}}}, nil
		},
		ListManagedPostgresDatabasesFunc: func(_ context.Context, id string) ([]flaps.ManagedPostgresDatabase, error) {
			return []flaps.ManagedPostgresDatabase{{Name: "appdb"}}, nil
		},
		GetManagedPostgresUserCredentialsFunc: func(_ context.Context, id, username string) (flaps.ManagedPostgresUserCredentials, error) {
			return flaps.ManagedPostgresUserCredentials{Username: username, Password: "alice-pass"}, nil
		},
		CreateManagedPostgresAttachmentFunc: func(_ context.Context, id string, req flaps.CreateManagedPostgresAttachmentRequest) (flaps.ManagedPostgresAttachment, error) {
			return flaps.ManagedPostgresAttachment{}, nil
		},
		ListAppSecretsFunc: func(_ context.Context, appName string, version *uint64, show bool) ([]fly.AppSecret, error) {
			return nil, nil
		},
		UpdateAppSecretsFunc: func(_ context.Context, appName string, values map[string]*string) (*fly.UpdateAppSecretsResp, error) {
			return &fly.UpdateAppSecretsResp{Version: 1}, nil
		},
	}
}

// fakeCreateSecretAPI serves handler as the Machines API and returns a
// NewRequestFunc for the mock FlapsClient that sends the requests flapsutil
// builds itself, such as the create-only secret, to it.
func fakeCreateSecretAPI(t *testing.T, handler http.HandlerFunc) func(context.Context, string, string, any, map[string][]string) (*http.Request, error) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	t.Setenv("FLY_FLAPS_BASE_URL", server.URL)
	client, err := flaps.NewWithOptions(context.Background(), flaps.NewClientOpts{Tokens: tokens.Parse("FlyV1 fake")})
	require.NoError(t, err)

	return client.NewRequest
}

// createdSecret is a request the fake create-only route received.
type createdSecret struct {
	Path  string
	Value string
}

// recordingCreateSecretAPI is fakeCreateSecretAPI with a route that creates
// every secret it's sent and records the requests in *created.
func recordingCreateSecretAPI(t *testing.T, created *[]createdSecret) func(context.Context, string, string, any, map[string][]string) (*http.Request, error) {
	t.Helper()

	return fakeCreateSecretAPI(t, func(w http.ResponseWriter, r *http.Request) {
		var body fly.SetAppSecretRequest
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&body) != nil {
			w.WriteHeader(http.StatusBadRequest)

			return
		}
		*created = append(*created, createdSecret{Path: r.URL.Path, Value: body.Value})
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(fly.SetAppSecretResp{AppSecret: fly.AppSecret{Name: path.Base(path.Dir(r.URL.Path))}, Version: 7})
	})
}

// minimalAttachLegacyClient returns a mock MpgV2Client with the cluster
// credentials needed by RunAttach pre-set. Callers override specific Func
// fields as needed.
func minimalAttachLegacyClient() *mock.MpgV2Client {
	return &mock.MpgV2Client{
		GetClusterByIdFunc: func(_ context.Context, id string) (mpgv2.GetClusterResponse, error) {
			return mpgv2.GetClusterResponse{
				Credentials: mpgv2.GetClusterCredentialsResponse{
					User:          "default_user",
					Password:      "default-pass",
					DBName:        "default_db",
					ConnectionUri: "postgres://default_user:default-pass@pooler.fly.dev:5432/default_db",
				},
			}, nil
		},
		GetUserCredentialsFunc: func(_ context.Context, id, username string) (mpgv2.GetUserCredentialsResponse, error) {
			return mpgv2.GetUserCredentialsResponse{
				Data: struct {
					User     string `json:"username"`
					Password string `json:"password"`
				}{User: username, Password: "legacy-pass"},
			}, nil
		},
		CreateAttachmentFunc: func(_ context.Context, clusterID string, input mpgv2.CreateAttachmentInput) (mpgv2.CreateAttachmentResponse, error) {
			return mpgv2.CreateAttachmentResponse{}, nil
		},
	}
}

// wantSecretOutput returns the expected stdout for a successful attach.
func wantSecretOutput(appName, varName, uri string) string {
	return "\nPostgres cluster mpg-123 is being attached to " + appName + "\n" +
		"The following secret was added to " + appName + ":\n" +
		"  " + varName + "=" + uri + "\n"
}

func TestBuildConnectionUri_invalidBase(t *testing.T) {
	_, err := buildConnectionUri("postgres://default_user:default-pass@host:notaport/db", "user", "pass", "database")
	require.EqualError(t, err, `invalid port ":notaport" after host`)
}

// TestRunAttach_publicSuccess verifies the happy path using all public APIs
func TestRunAttach_publicSuccess(t *testing.T) {
	ctx, stdout, stderr, flags := attachTestContext(t)
	addAttachFlags(flags)
	require.NoError(t, flags.Set("username", "alice"))
	require.NoError(t, flags.Set("database", "appdb"))

	flapsClient := minimalAttachFlapsClient(t)
	flapsClient.CreateManagedPostgresAttachmentFunc = func(_ context.Context, id string, req flaps.CreateManagedPostgresAttachmentRequest) (flaps.ManagedPostgresAttachment, error) {
		require.Equal(t, "mpg-123", id)
		require.Equal(t, "my-app", req.AppName)

		return flaps.ManagedPostgresAttachment{PostgresClusterID: id, AppName: req.AppName, AttachedAt: "2024-01-01T00:00:00Z"}, nil
	}
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
	ctx = mpgv2.NewContextWithClient(ctx, minimalAttachLegacyClient())

	err := RunAttach(ctx, "mpg-123")
	require.NoError(t, err)

	// URI: alice's credentials substituted from the public endpoint, path set to appdb.
	wantUri := "postgres://alice:alice-pass@pooler.fly.dev:5432/appdb"
	require.Equal(t, wantSecretOutput("my-app", "DATABASE_URL", wantUri), stdout.String())
	require.Empty(t, stderr.String())
}

// TestRunAttach_usernameUsesClusterDatabase verifies that selecting a user without
// --database still preserves the cluster credential DB name
func TestRunAttach_usernameUsesClusterDatabase(t *testing.T) {
	ctx, stdout, stderr, flags := attachTestContext(t)
	addAttachFlags(flags)
	require.NoError(t, flags.Set("username", "alice"))

	ctx = flapsutil.NewContextWithClient(ctx, minimalAttachFlapsClient(t))
	ctx = mpgv2.NewContextWithClient(ctx, minimalAttachLegacyClient())

	require.NoError(t, RunAttach(ctx, "mpg-123"))
	require.Equal(t, wantSecretOutput("my-app", "DATABASE_URL", "postgres://alice:alice-pass@pooler.fly.dev:5432/default_db"), stdout.String())
	require.Empty(t, stderr.String())
}

// TestRunAttach_noUsernameDefaultCredentials verifies that when no username is provided,
// the legacy cluster credentials are used directly
func TestRunAttach_noUsernameDefaultCredentials(t *testing.T) {
	ctx, stdout, stderr, flags := attachTestContext(t)
	addAttachFlags(flags)
	// No username or database flags set.

	flapsClient := minimalAttachFlapsClient(t)
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
	ctx = mpgv2.NewContextWithClient(ctx, minimalAttachLegacyClient())

	err := RunAttach(ctx, "mpg-123")
	require.NoError(t, err)

	// Default credentials used; database defaults to default_db.
	wantUri := "postgres://default_user:default-pass@pooler.fly.dev:5432/default_db"
	require.Equal(t, wantSecretOutput("my-app", "DATABASE_URL", wantUri), stdout.String())
	require.Empty(t, stderr.String())
}

// TestRunAttach_databaseURL verifies that attach hands out the credentials'
// database_url (the direct URL on fly-proxy routing), and the pooled
// pgbouncer_uri when an older ui-ex doesn't send database_url.
func TestRunAttach_databaseURL(t *testing.T) {
	tests := []struct {
		name        string
		databaseURL string
		wantUri     string
	}{
		{
			name:        "database_url is used",
			databaseURL: "postgres://default_user:default-pass@direct.fly.dev:5432/default_db",
			wantUri:     "postgres://alice:alice-pass@direct.fly.dev:5432/appdb",
		},
		{
			name:    "pgbouncer_uri without database_url",
			wantUri: "postgres://alice:alice-pass@pooler.fly.dev:5432/appdb",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stdout, stderr, flags := attachTestContext(t)
			addAttachFlags(flags)
			require.NoError(t, flags.Set("username", "alice"))
			require.NoError(t, flags.Set("database", "appdb"))

			var created []createdSecret
			flapsClient := minimalAttachFlapsClient(t)
			flapsClient.NewRequestFunc = recordingCreateSecretAPI(t, &created)
			legacyClient := minimalAttachLegacyClient()
			legacyClient.GetClusterByIdFunc = func(context.Context, string) (mpgv2.GetClusterResponse, error) {
				return mpgv2.GetClusterResponse{
					Credentials: mpgv2.GetClusterCredentialsResponse{
						User:          "default_user",
						Password:      "default-pass",
						DBName:        "default_db",
						ConnectionUri: "postgres://default_user:default-pass@pooler.fly.dev:5432/default_db",
						DatabaseURL:   tt.databaseURL,
					},
				}, nil
			}
			ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
			ctx = mpgv2.NewContextWithClient(ctx, legacyClient)

			require.NoError(t, RunAttach(ctx, "mpg-123"))
			require.Equal(t, []createdSecret{{Path: "/v1/apps/my-app/secrets/DATABASE_URL/create", Value: tt.wantUri}}, created)
			require.Equal(t, wantSecretOutput("my-app", "DATABASE_URL", tt.wantUri), stdout.String())
			require.Empty(t, stderr.String())
		})
	}
}

// TestRunAttach_customVariableName verifies that a custom secret variable name is respected
func TestRunAttach_customVariableName(t *testing.T) {
	ctx, stdout, stderr, flags := attachTestContext(t)
	addAttachFlags(flags)
	require.NoError(t, flags.Set("variable-name", "MY_PG_URL"))
	// No username or database.

	var created []createdSecret
	flapsClient := minimalAttachFlapsClient(t)
	flapsClient.NewRequestFunc = recordingCreateSecretAPI(t, &created)
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
	ctx = mpgv2.NewContextWithClient(ctx, minimalAttachLegacyClient())

	err := RunAttach(ctx, "mpg-123")
	require.NoError(t, err)

	wantUri := "postgres://default_user:default-pass@pooler.fly.dev:5432/default_db"
	require.Equal(t, []createdSecret{{Path: "/v1/apps/my-app/secrets/MY_PG_URL/create", Value: wantUri}}, created)
	require.Equal(t, wantSecretOutput("my-app", "MY_PG_URL", wantUri), stdout.String())
	require.Empty(t, stderr.String())
}

// TestRunAttach_secretAlreadySet verifies that an existing secret prevents overwrite
func TestRunAttach_secretAlreadySet(t *testing.T) {
	ctx, _, _, flags := attachTestContext(t)
	addAttachFlags(flags)

	flapsClient := minimalAttachFlapsClient(t)
	flapsClient.ListAppSecretsFunc = func(_ context.Context, appName string, version *uint64, show bool) ([]fly.AppSecret, error) {
		require.Equal(t, "my-app", appName)

		return []fly.AppSecret{{Name: "DATABASE_URL"}}, nil
	}
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
	ctx = mpgv2.NewContextWithClient(ctx, minimalAttachLegacyClient())

	err := RunAttach(ctx, "mpg-123")
	require.ErrorContains(t, err, "already has DATABASE_URL set")
}

// TestRunAttach_invalidConnectionUriError verifies that an empty connection URI is rejected
func TestRunAttach_invalidConnectionUriError(t *testing.T) {
	ctx, _, _, flags := attachTestContext(t)
	addAttachFlags(flags)
	// No username.

	flapsClient := minimalAttachFlapsClient(t)
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
	ctx = mpgv2.NewContextWithClient(ctx, &mock.MpgV2Client{
		GetClusterByIdFunc: func(_ context.Context, id string) (mpgv2.GetClusterResponse, error) {
			return mpgv2.GetClusterResponse{
				Credentials: mpgv2.GetClusterCredentialsResponse{
					User:          "default_user",
					Password:      "default-pass",
					DBName:        "default_db",
					ConnectionUri: "", // Empty: triggers error.
				},
			}, nil
		},
	})

	err := RunAttach(ctx, "mpg-123")
	require.Error(t, err)
	require.Contains(t, err.Error(), "connection URI is empty")
}

// TestRunAttach_waitsForWakingCluster verifies that attach waits for a cluster
// that was paused for being idle instead of failing on its missing credentials
func TestRunAttach_waitsForWakingCluster(t *testing.T) {
	ctx, stdout, _, flags := attachTestContext(t)
	ctx = mpgv2.WithWakeWait(ctx, mpgv2.WakeWait{Timeout: time.Minute, Interval: time.Millisecond})
	addAttachFlags(flags)

	awake := minimalAttachLegacyClient()
	legacyClient := minimalAttachLegacyClient()
	calls := 0
	legacyClient.GetClusterByIdFunc = func(ctx context.Context, id string) (mpgv2.GetClusterResponse, error) {
		calls++
		if calls == 1 {
			return mpgv2.GetClusterResponse{
				Credentials: mpgv2.GetClusterCredentialsResponse{Status: mpgv2.CredentialsStatusWaking},
			}, nil
		}

		return awake.GetClusterByIdFunc(ctx, id)
	}
	ctx = flapsutil.NewContextWithClient(ctx, minimalAttachFlapsClient(t))
	ctx = mpgv2.NewContextWithClient(ctx, legacyClient)

	err := RunAttach(ctx, "mpg-123")
	require.NoError(t, err)
	require.Equal(t, 2, calls)
	require.Contains(t, stdout.String(), "Cluster mpg-123 is paused and waking up, waiting for it...")
	require.Contains(t, stdout.String(), "DATABASE_URL")
}

// TestRunAttach_stillWakingClusterError verifies that attach names the cause
// when the cluster is still waking after the wait
func TestRunAttach_stillWakingClusterError(t *testing.T) {
	ctx, _, _, flags := attachTestContext(t)
	ctx = mpgv2.WithWakeWait(ctx, mpgv2.WakeWait{})
	addAttachFlags(flags)

	legacyClient := minimalAttachLegacyClient()
	legacyClient.GetClusterByIdFunc = func(context.Context, string) (mpgv2.GetClusterResponse, error) {
		return mpgv2.GetClusterResponse{
			Credentials: mpgv2.GetClusterCredentialsResponse{Status: mpgv2.CredentialsStatusWaking},
		}, nil
	}
	ctx = flapsutil.NewContextWithClient(ctx, minimalAttachFlapsClient(t))
	ctx = mpgv2.NewContextWithClient(ctx, legacyClient)

	err := RunAttach(ctx, "mpg-123")
	require.ErrorIs(t, err, mpgv2.ErrClusterWaking)
}

// TestRunAttach_checksSecretBeforeWaiting verifies that an app that already
// has the secret is refused before the cluster is looked up, and so woken
func TestRunAttach_checksSecretBeforeWaiting(t *testing.T) {
	ctx, _, _, flags := attachTestContext(t)
	addAttachFlags(flags)

	flapsClient := minimalAttachFlapsClient(t)
	flapsClient.ListAppSecretsFunc = func(context.Context, string, *uint64, bool) ([]fly.AppSecret, error) {
		return []fly.AppSecret{{Name: "DATABASE_URL"}}, nil
	}
	legacyClient := minimalAttachLegacyClient()
	legacyClient.GetClusterByIdFunc = func(context.Context, string) (mpgv2.GetClusterResponse, error) {
		t.Fatal("the cluster was looked up")

		return mpgv2.GetClusterResponse{}, nil
	}
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
	ctx = mpgv2.NewContextWithClient(ctx, legacyClient)

	err := RunAttach(ctx, "mpg-123")
	require.ErrorContains(t, err, "already has DATABASE_URL set")
}

// TestRunAttach_interactiveWaitsBeforeListingUsers verifies that an interactive
// attach waits for a waking cluster before the lookups its prompts need
func TestRunAttach_interactiveWaitsBeforeListingUsers(t *testing.T) {
	ctx, _, _, flags := attachTestContext(t)
	ctx = mpgv2.WithWakeWait(ctx, mpgv2.WakeWait{Timeout: time.Minute, Interval: time.Millisecond})
	addAttachFlags(flags)
	ios := iostreams.FromContext(ctx)
	ios.SetStdinTTY(true)
	ios.SetStdoutTTY(true)
	require.True(t, ios.IsInteractive())

	awake := minimalAttachLegacyClient()
	legacyClient := minimalAttachLegacyClient()
	calls := 0
	legacyClient.GetClusterByIdFunc = func(ctx context.Context, id string) (mpgv2.GetClusterResponse, error) {
		calls++
		if calls == 1 {
			return mpgv2.GetClusterResponse{
				Credentials: mpgv2.GetClusterCredentialsResponse{Status: mpgv2.CredentialsStatusWaking},
			}, nil
		}

		return awake.GetClusterByIdFunc(ctx, id)
	}
	stop := errors.New("users listed")
	flapsClient := minimalAttachFlapsClient(t)
	flapsClient.ListManagedPostgresUsersWithSupportFunc = func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
		require.Equal(t, 2, calls, "users were listed before the cluster was awake")

		return flaps.ManagedPostgresUserList{}, stop
	}
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
	ctx = mpgv2.NewContextWithClient(ctx, legacyClient)

	err := RunAttach(ctx, "mpg-123")
	require.ErrorIs(t, err, stop)
}

// TestRunAttach_attachmentWarningOnly verifies that a failed attachment creation produces
// a warning but does not fail the overall attach
func TestRunAttach_attachmentWarningOnly(t *testing.T) {
	ctx, _, stderr, flags := attachTestContext(t)
	addAttachFlags(flags)
	require.NoError(t, flags.Set("username", "alice"))
	require.NoError(t, flags.Set("database", "appdb"))

	flapsClient := minimalAttachFlapsClient(t)
	flapsClient.CreateManagedPostgresAttachmentFunc = func(_ context.Context, id string, req flaps.CreateManagedPostgresAttachmentRequest) (flaps.ManagedPostgresAttachment, error) {
		return flaps.ManagedPostgresAttachment{}, errors.New("attachment failed")
	}
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
	ctx = mpgv2.NewContextWithClient(ctx, minimalAttachLegacyClient())

	err := RunAttach(ctx, "mpg-123")
	require.NoError(t, err, "attachment failure should be warning-only")
	require.Contains(t, stderr.String(), "Warning: failed to create attachment record")
}

// TestRunAttach_attachmentFallbackOnNotFound verifies that a classified 404 from the public
// attachment API falls back to the legacy client
func TestRunAttach_attachmentFallbackOnNotFound(t *testing.T) {
	ctx, _, stderr, flags := attachTestContext(t)
	addAttachFlags(flags)
	require.NoError(t, flags.Set("username", "alice"))
	require.NoError(t, flags.Set("database", "appdb"))

	flapsClient := minimalAttachFlapsClient(t)
	flapsClient.CreateManagedPostgresAttachmentFunc = func(_ context.Context, id string, req flaps.CreateManagedPostgresAttachmentRequest) (flaps.ManagedPostgresAttachment, error) {
		return flaps.ManagedPostgresAttachment{}, flaps.ErrFlapsNotFound
	}
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)

	legacyCalled := false
	legacyClient := minimalAttachLegacyClient()
	legacyClient.CreateAttachmentFunc = func(_ context.Context, clusterID string, input mpgv2.CreateAttachmentInput) (mpgv2.CreateAttachmentResponse, error) {
		legacyCalled = true
		require.Equal(t, "mpg-123", clusterID)
		require.Equal(t, "my-app", input.AppName)

		return mpgv2.CreateAttachmentResponse{}, nil
	}
	ctx = mpgv2.NewContextWithClient(ctx, legacyClient)

	err := RunAttach(ctx, "mpg-123")
	require.NoError(t, err)
	require.True(t, legacyCalled, "legacy CreateAttachment should be called after public 404")
	require.Empty(t, stderr.String(), "no warning on successful fallback")
}

// TestRunAttach_userCredentialsFallback verifies that GetUserCredentials falls back to the
// legacy client on a classified 404. This exercises the full RunAttach flow with the
// username flag set
func TestRunAttach_userCredentialsFallback(t *testing.T) {
	ctx, stdout, stderr, flags := attachTestContext(t)
	addAttachFlags(flags)
	require.NoError(t, flags.Set("username", "alice"))
	require.NoError(t, flags.Set("database", "appdb"))

	flapsClient := minimalAttachFlapsClient(t)
	flapsClient.GetManagedPostgresUserCredentialsFunc = func(_ context.Context, id, username string) (flaps.ManagedPostgresUserCredentials, error) {
		return flaps.ManagedPostgresUserCredentials{}, flaps.ErrFlapsNotFound
	}
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)

	legacyCalled := false
	legacyClient := minimalAttachLegacyClient()
	legacyClient.GetUserCredentialsFunc = func(_ context.Context, id, username string) (mpgv2.GetUserCredentialsResponse, error) {
		legacyCalled = true
		require.Equal(t, "mpg-123", id)
		require.Equal(t, "alice", username)

		return mpgv2.GetUserCredentialsResponse{
			Data: struct {
				User     string `json:"username"`
				Password string `json:"password"`
			}{User: "alice", Password: "legacy-alice-pass"},
		}, nil
	}
	ctx = mpgv2.NewContextWithClient(ctx, legacyClient)

	err := RunAttach(ctx, "mpg-123")
	require.NoError(t, err)
	require.True(t, legacyCalled, "legacy GetUserCredentials should be called after public 404")

	// Verify the legacy password was used in the URI.
	wantUri := "postgres://alice:legacy-alice-pass@pooler.fly.dev:5432/appdb"
	require.Equal(t, wantSecretOutput("my-app", "DATABASE_URL", wantUri), stdout.String())
	require.Empty(t, stderr.String())
}

// TestListDatabasesPublicFirst exercises the extracted helper directly
func TestListDatabasesPublicFirst(t *testing.T) {
	tests := []struct {
		name            string
		publicDatabases []flaps.ManagedPostgresDatabase
		publicErr       error
		legacyDatabases []mpgv2.Database
		legacyErr       error
		wantLegacy      bool
		wantDatabases   []mpgv2.Database
		wantErr         string
	}{
		{
			name:            "uses Machines API",
			publicDatabases: []flaps.ManagedPostgresDatabase{{Name: "appdb"}},
			wantDatabases:   []mpgv2.Database{{Name: "appdb"}},
		},
		{
			name:            "falls back to legacy on public 404",
			publicErr:       flaps.ErrFlapsNotFound,
			legacyDatabases: []mpgv2.Database{{Name: "legacy_db"}},
			wantLegacy:      true,
			wantDatabases:   []mpgv2.Database{{Name: "legacy_db"}},
		},
		{
			name:      "propagates non-404 public error without fallback",
			publicErr: errors.New("internal server error"),
			wantErr:   "internal server error",
		},
		{
			name:       "propagates legacy error after public 404 fallback",
			publicErr:  flaps.ErrFlapsNotFound,
			legacyErr:  errors.New("legacy boom"),
			wantLegacy: true,
			wantErr:    "legacy boom",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			publicCalls, legacyCalls := 0, 0
			flapsClient := &mock.FlapsClient{
				ListManagedPostgresDatabasesFunc: func(_ context.Context, id string) ([]flaps.ManagedPostgresDatabase, error) {
					publicCalls++
					require.Equal(t, "mpg-123", id)

					return tt.publicDatabases, tt.publicErr
				},
			}
			legacyClient := &mock.MpgV2Client{
				ListDatabasesFunc: func(_ context.Context, id string) (mpgv2.ListDatabasesResponse, error) {
					legacyCalls++
					require.Equal(t, "mpg-123", id)

					return mpgv2.ListDatabasesResponse{Data: tt.legacyDatabases}, tt.legacyErr
				},
			}

			databases, err := listDatabasesPublicFirst(ctx, flapsClient, legacyClient, "mpg-123")
			if tt.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.wantErr)
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.wantDatabases, databases)
			}
			require.Equal(t, 1, publicCalls)
			require.Equal(t, tt.wantLegacy, legacyCalls == 1)
		})
	}
}

// TestCreateUserPublicFirst exercises the extracted helper directly
func TestCreateUserPublicFirst(t *testing.T) {
	tests := []struct {
		name       string
		publicUser flaps.ManagedPostgresUser
		publicErr  error
		legacyUser mpgv2.User
		legacyErr  error
		wantLegacy bool
		wantUser   mpgv2.User
		wantErr    string
	}{
		{
			name:       "uses Machines API",
			publicUser: flaps.ManagedPostgresUser{Username: "newuser", Role: flaps.ManagedPostgresUserRoleWriter},
			wantUser:   mpgv2.User{Name: "newuser", Role: "writer"},
		},
		{
			name:       "falls back to legacy on public 404",
			publicErr:  flaps.ErrFlapsNotFound,
			legacyUser: mpgv2.User{Name: "newuser", Role: "reader"},
			wantLegacy: true,
			wantUser:   mpgv2.User{Name: "newuser", Role: "reader"},
		},
		{
			name:    "success without a name is an error",
			wantErr: "the API reported success for cluster mpg-123 but returned no user; the user may have been created anyway",
		},
		{
			name:      "propagates non-404 public error without fallback",
			publicErr: errors.New("conflict: user already exists"),
			wantErr:   "conflict: user already exists",
		},
		{
			name:       "propagates legacy error after public 404 fallback",
			publicErr:  flaps.ErrFlapsNotFound,
			legacyErr:  errors.New("legacy boom"),
			wantLegacy: true,
			wantErr:    "legacy boom",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			publicCalls, legacyCalls := 0, 0
			flapsClient := &mock.FlapsClient{
				CreateManagedPostgresUserFunc: func(_ context.Context, id string, req flaps.CreateManagedPostgresUserRequest) (flaps.ManagedPostgresUser, error) {
					publicCalls++
					require.Equal(t, "mpg-123", id)
					require.Equal(t, "newuser", req.Username)
					require.Equal(t, "writer", req.Role)

					return tt.publicUser, tt.publicErr
				},
			}
			legacyClient := &mock.MpgV2Client{
				CreateUserWithRoleFunc: func(_ context.Context, id string, input mpgv2.CreateUserWithRoleInput) (mpgv2.CreateUserWithRoleResponse, error) {
					legacyCalls++
					require.Equal(t, "mpg-123", id)
					require.Equal(t, "newuser", input.Username)
					require.Equal(t, "writer", input.Role)

					return mpgv2.CreateUserWithRoleResponse{Data: tt.legacyUser}, tt.legacyErr
				},
			}

			user, err := createUserPublicFirst(ctx, flapsClient, legacyClient, "mpg-123", "newuser", "writer", nil)
			if tt.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.wantErr)
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.wantUser, user)
			}
			require.Equal(t, 1, publicCalls)
			require.Equal(t, tt.wantLegacy, legacyCalls == 1)
		})
	}
}

// TestCreateDatabasePublicFirst exercises the extracted helper directly
func TestCreateDatabasePublicFirst(t *testing.T) {
	tests := []struct {
		name       string
		publicErr  error
		legacyErr  error
		wantLegacy bool
		wantErr    string
	}{
		{
			name: "uses Machines API",
		},
		{
			name:       "falls back to legacy on public 404",
			publicErr:  flaps.ErrFlapsNotFound,
			wantLegacy: true,
		},
		{
			name:      "propagates non-404 public error without fallback",
			publicErr: errors.New("conflict: database already exists"),
			wantErr:   "conflict: database already exists",
		},
		{
			name:       "propagates legacy error after public 404 fallback",
			publicErr:  flaps.ErrFlapsNotFound,
			legacyErr:  errors.New("legacy boom"),
			wantLegacy: true,
			wantErr:    "legacy boom",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			publicCalls, legacyCalls := 0, 0
			flapsClient := &mock.FlapsClient{
				CreateManagedPostgresDatabaseFunc: func(_ context.Context, id string, req flaps.CreateManagedPostgresDatabaseRequest) (flaps.ManagedPostgresDatabase, error) {
					publicCalls++
					require.Equal(t, "mpg-123", id)
					require.Equal(t, "newdb", req.Name)

					return flaps.ManagedPostgresDatabase{Name: "newdb"}, tt.publicErr
				},
			}
			legacyClient := &mock.MpgV2Client{
				CreateDatabaseFunc: func(_ context.Context, id string, input mpgv2.CreateDatabaseInput) error {
					legacyCalls++
					require.Equal(t, "mpg-123", id)
					require.Equal(t, "newdb", input.Name)

					return tt.legacyErr
				},
			}

			err := createDatabasePublicFirst(ctx, flapsClient, legacyClient, "mpg-123", "newdb")
			if tt.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, 1, publicCalls)
			require.Equal(t, tt.wantLegacy, legacyCalls == 1)
		})
	}
}

// See TestRunUsersCreateIsNotRetried: attach creates users the same way.
func TestCreateUserPublicFirstIsNotRetried(t *testing.T) {
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer server.Close()
	httpClient, err := fly.NewHTTPClient(nil, http.DefaultTransport)
	require.NoError(t, err)

	flapsClient := &mock.FlapsClient{CreateManagedPostgresUserFunc: func(ctx context.Context, _ string, _ flaps.CreateManagedPostgresUserRequest) (flaps.ManagedPostgresUser, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, nil)
		require.NoError(t, err)
		res, err := httpClient.Do(req)
		require.NoError(t, err)
		res.Body.Close()

		return flaps.ManagedPostgresUser{}, &flaps.FlapsError{OriginalError: errors.New("bad gateway"), ResponseStatusCode: res.StatusCode}
	}}

	_, err = createUserPublicFirst(context.Background(), flapsClient, &mock.MpgV2Client{}, "mpg-123", "newuser", "writer", nil)
	require.ErrorContains(t, err, "the API returned status 502 for cluster mpg-123")
	require.ErrorContains(t, err, "fly mpg users list mpg-123")
	require.Equal(t, 1, hits)
}

// TestRunAttach_createsSecretWithoutOverwriting verifies that the secret is
// written through the create-only route, never the overwriting setter, and
// that its version is kept for later deploys.
func TestRunAttach_createsSecretWithoutOverwriting(t *testing.T) {
	ctx, stdout, stderr, flags := attachTestContext(t)
	addAttachFlags(flags)

	var created []createdSecret
	flapsClient := minimalAttachFlapsClient(t)
	flapsClient.NewRequestFunc = recordingCreateSecretAPI(t, &created)
	flapsClient.UpdateAppSecretsFunc = func(context.Context, string, map[string]*string) (*fly.UpdateAppSecretsResp, error) {
		t.Fatal("the overwriting setter must not be called when the create-only route exists")

		return nil, nil
	}
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
	ctx = mpgv2.NewContextWithClient(ctx, minimalAttachLegacyClient())

	require.NoError(t, RunAttach(ctx, "mpg-123"))

	wantUri := "postgres://default_user:default-pass@pooler.fly.dev:5432/default_db"
	require.Equal(t, []createdSecret{{Path: "/v1/apps/my-app/secrets/DATABASE_URL/create", Value: wantUri}}, created)
	minvers, err := appsecrets.GetMinvers("my-app")
	require.NoError(t, err)
	require.NotNil(t, minvers)
	require.Equal(t, uint64(7), *minvers)
	require.Equal(t, wantSecretOutput("my-app", "DATABASE_URL", wantUri), stdout.String())
	require.Empty(t, stderr.String())
}

// TestRunAttach_secretSetDuringAttach verifies that a secret set after the
// upfront check is left alone and reported like one found by that check.
func TestRunAttach_secretSetDuringAttach(t *testing.T) {
	ctx, stdout, _, flags := attachTestContext(t)
	addAttachFlags(flags)

	flapsClient := minimalAttachFlapsClient(t)
	flapsClient.NewRequestFunc = fakeCreateSecretAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":"already_exists"}`)
	})
	flapsClient.UpdateAppSecretsFunc = func(context.Context, string, map[string]*string) (*fly.UpdateAppSecretsResp, error) {
		t.Fatal("a conflict must not fall back to the overwriting setter")

		return nil, nil
	}
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
	ctx = mpgv2.NewContextWithClient(ctx, minimalAttachLegacyClient())

	err := RunAttach(ctx, "mpg-123")
	require.EqualError(t, err, "app my-app already has DATABASE_URL set. Use 'fly secrets unset DATABASE_URL' to remove it first")
	require.NotContains(t, stdout.String(), "default-pass")
}

// TestRunAttach_createRouteMissing verifies that attach keeps working with the
// overwriting setter while the Machines API doesn't have the create-only route,
// and only then: other failures of the route are returned as they are.
func TestRunAttach_createRouteMissing(t *testing.T) {
	wantUri := "postgres://default_user:default-pass@pooler.fly.dev:5432/default_db"

	for _, tt := range []struct {
		name         string
		status       int
		body         string
		wantFallback bool
		wantErr      string
	}{
		// What the API's router answers for a path it has no route for.
		{name: "unknown route", status: http.StatusNotFound, body: "404 page not found\n", wantFallback: true},
		{name: "method not allowed", status: http.StatusMethodNotAllowed, body: "", wantFallback: true},
		{name: "app not found", status: http.StatusNotFound, body: `{"error":"app not found"}`, wantErr: "app not found"},
		{name: "permission denied", status: http.StatusForbidden, body: `{"error":"permission_denied"}`, wantErr: "permission_denied"},
		{name: "unauthorized", status: http.StatusUnauthorized, body: "unauthorized", wantErr: "the API returned status 401: unauthorized"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stdout, _, flags := attachTestContext(t)
			addAttachFlags(flags)

			var requests int
			var updated map[string]*string
			flapsClient := minimalAttachFlapsClient(t)
			flapsClient.NewRequestFunc = fakeCreateSecretAPI(t, func(w http.ResponseWriter, r *http.Request) {
				requests++
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			})
			flapsClient.UpdateAppSecretsFunc = func(_ context.Context, appName string, values map[string]*string) (*fly.UpdateAppSecretsResp, error) {
				require.Equal(t, "my-app", appName)
				updated = values

				return &fly.UpdateAppSecretsResp{Version: 3}, nil
			}
			ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
			ctx = mpgv2.NewContextWithClient(ctx, minimalAttachLegacyClient())

			err := RunAttach(ctx, "mpg-123")
			require.Equal(t, 1, requests)

			if !tt.wantFallback {
				require.EqualError(t, err, tt.wantErr)
				require.Nil(t, updated)
				require.Empty(t, stdout.String())

				return
			}

			require.NoError(t, err)
			require.Len(t, updated, 1)
			require.Equal(t, wantUri, *updated["DATABASE_URL"])
			require.Equal(t, wantSecretOutput("my-app", "DATABASE_URL", wantUri), stdout.String())
		})
	}
}

// TestRunAttach_hideConnectionString verifies that --hide-connection-string
// names the secret without printing its value, whichever way it was set.
func TestRunAttach_hideConnectionString(t *testing.T) {
	for _, tt := range []struct {
		name         string
		routeMissing bool
	}{
		{name: "create-only route"},
		{name: "fallback setter", routeMissing: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stdout, stderr, flags := attachTestContext(t)
			addAttachFlags(flags)
			require.NoError(t, flags.Set("username", "alice"))
			require.NoError(t, flags.Set("hide-connection-string", "true"))

			flapsClient := minimalAttachFlapsClient(t)
			if tt.routeMissing {
				flapsClient.NewRequestFunc = fakeCreateSecretAPI(t, http.NotFound)
			}
			ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
			ctx = mpgv2.NewContextWithClient(ctx, minimalAttachLegacyClient())

			require.NoError(t, RunAttach(ctx, "mpg-123"))
			require.Equal(t, "\nPostgres cluster mpg-123 is being attached to my-app\n"+
				"The following secret was added to my-app:\n"+
				"  DATABASE_URL\n", stdout.String())
			require.NotContains(t, stdout.String(), "alice-pass")
			require.NotContains(t, stdout.String(), "postgres://")
			require.Empty(t, stderr.String())
		})
	}
}

// TestRunAttach_versionSaveFailureWarns verifies that once the secret is set,
// failing to save its version locally only warns: the attachment is still
// recorded and the result printed, so the secret doesn't block a rerun.
func TestRunAttach_versionSaveFailureWarns(t *testing.T) {
	ctx, stdout, stderr, flags := attachTestContext(t)
	addAttachFlags(flags)
	dir := t.TempDir()
	t.Chdir(dir) // the config lock file lands in the working directory under tests
	// A directory in place of config.yml fails even when tests run as root.
	require.NoError(t, os.Mkdir(filepath.Join(dir, config.FileName), 0o700))
	ctx = state.WithConfigDirectory(ctx, dir)

	var attached bool
	flapsClient := minimalAttachFlapsClient(t)
	flapsClient.CreateManagedPostgresAttachmentFunc = func(context.Context, string, flaps.CreateManagedPostgresAttachmentRequest) (flaps.ManagedPostgresAttachment, error) {
		attached = true

		return flaps.ManagedPostgresAttachment{}, nil
	}
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
	ctx = mpgv2.NewContextWithClient(ctx, minimalAttachLegacyClient())

	require.NoError(t, RunAttach(ctx, "mpg-123"))
	require.True(t, attached)
	require.Contains(t, stderr.String(), "Warning: DATABASE_URL was set, but saving the app's secrets version locally failed")
	require.Equal(t, wantSecretOutput("my-app", "DATABASE_URL", "postgres://default_user:default-pass@pooler.fly.dev:5432/default_db"), stdout.String())
}

// TestRunAttach_createdWithUnreadableAnswer verifies that a 201 whose body
// can't be read counts as created, and that the version is then looked up.
func TestRunAttach_createdWithUnreadableAnswer(t *testing.T) {
	ctx, stdout, stderr, flags := attachTestContext(t)
	addAttachFlags(flags)

	var unset []string
	flapsClient := minimalAttachFlapsClient(t)
	flapsClient.NewRequestFunc = fakeCreateSecretAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
	flapsClient.UpdateAppSecretsFunc = func(_ context.Context, appName string, values map[string]*string) (*fly.UpdateAppSecretsResp, error) {
		for name, value := range values {
			require.Nil(t, value, "the secret must not be set again")
			unset = append(unset, name)
		}

		return &fly.UpdateAppSecretsResp{Version: 9}, nil
	}
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
	ctx = mpgv2.NewContextWithClient(ctx, minimalAttachLegacyClient())

	require.NoError(t, RunAttach(ctx, "mpg-123"))
	require.Len(t, unset, 1)
	require.True(t, strings.HasPrefix(unset[0], "BogusDummySecret_"))
	minvers, err := appsecrets.GetMinvers("my-app")
	require.NoError(t, err)
	require.NotNil(t, minvers)
	require.Equal(t, uint64(9), *minvers)
	require.Equal(t, wantSecretOutput("my-app", "DATABASE_URL", "postgres://default_user:default-pass@pooler.fly.dev:5432/default_db"), stdout.String())
	require.Empty(t, stderr.String())
}

// A user limited to databases is attached only to one of them, so the app
// never gets a DATABASE_URL that can't connect.
func TestRunAttach_limitedUser(t *testing.T) {
	for _, tt := range []struct {
		name      string
		databases []string
		database  string
		wantURI   string
		wantErr   string
	}{
		{name: "database in its list", databases: []string{"app1", "appdb"}, database: "appdb", wantURI: "postgres://alice:alice-pass@pooler.fly.dev:5432/appdb"},
		{name: "database outside its list", databases: []string{"app1"}, database: "appdb", wantErr: "user alice can't connect to database appdb; it is limited to app1"},
		{name: "cluster default outside its list", databases: []string{"app1"}, wantErr: "user alice can't connect to database default_db; it is limited to app1"},
		{name: "no databases left", wantErr: "user alice can't connect to any database; give it some with fly mpg users set-databases"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stdout, _, flags := attachTestContext(t)
			addAttachFlags(flags)
			require.NoError(t, flags.Set("username", "alice"))
			if tt.database != "" {
				require.NoError(t, flags.Set("database", tt.database))
			}

			attached := false
			flapsClient := minimalAttachFlapsClient(t)
			flapsClient.ListManagedPostgresUsersWithSupportFunc = func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
				return flaps.ManagedPostgresUserList{Users: []flaps.ManagedPostgresUser{{Username: "alice", Role: flaps.ManagedPostgresUserRoleCustom, Roles: []string{}, DatabasesLimited: true, Databases: tt.databases}}}, nil
			}
			flapsClient.CreateManagedPostgresAttachmentFunc = func(context.Context, string, flaps.CreateManagedPostgresAttachmentRequest) (flaps.ManagedPostgresAttachment, error) {
				attached = true

				return flaps.ManagedPostgresAttachment{}, nil
			}
			ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
			ctx = mpgv2.NewContextWithClient(ctx, minimalAttachLegacyClient())

			err := RunAttach(ctx, "mpg-123")
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				require.False(t, attached)
				require.Empty(t, stdout.String())

				return
			}
			require.NoError(t, err)
			require.True(t, attached)
			require.Equal(t, wantSecretOutput("my-app", "DATABASE_URL", tt.wantURI), stdout.String())
		})
	}
}

// attach -u checks the user's database limits, so a users list failure stops
// it with the reason, and a list without limits lets it through.
func TestRunAttach_userLimitsCheck(t *testing.T) {
	t.Run("list failure says why", func(t *testing.T) {
		ctx, stdout, _, flags := attachTestContext(t)
		addAttachFlags(flags)
		require.NoError(t, flags.Set("username", "alice"))
		flapsClient := minimalAttachFlapsClient(t)
		flapsClient.ListManagedPostgresUsersWithSupportFunc = func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
			return flaps.ManagedPostgresUserList{}, &flaps.FlapsError{ResponseStatusCode: 503, OriginalError: errors.New("service unavailable")}
		}
		ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
		ctx = mpgv2.NewContextWithClient(ctx, minimalAttachLegacyClient())

		require.EqualError(t, RunAttach(ctx, "mpg-123"), "couldn't check alice's database limits: service unavailable")
		require.Empty(t, stdout.String())
	})

	t.Run("fallback list without limits attaches", func(t *testing.T) {
		ctx, stdout, _, flags := attachTestContext(t)
		addAttachFlags(flags)
		require.NoError(t, flags.Set("username", "alice"))
		flapsClient := minimalAttachFlapsClient(t)
		flapsClient.ListManagedPostgresUsersWithSupportFunc = func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
			return flaps.ManagedPostgresUserList{}, flaps.ErrFlapsNotFound
		}
		legacyClient := minimalAttachLegacyClient()
		// The body an older postgresv2 sends: no roles or database fields.
		legacyClient.ListUsersFunc = func(context.Context, string) (mpgv2.ListUsersResponse, error) {
			var response mpgv2.ListUsersResponse
			require.NoError(t, json.Unmarshal([]byte(`{"data":[{"name":"alice","role":"custom"}]}`), &response))

			return response, nil
		}
		ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
		ctx = mpgv2.NewContextWithClient(ctx, legacyClient)

		require.NoError(t, RunAttach(ctx, "mpg-123"))
		require.Equal(t, wantSecretOutput("my-app", "DATABASE_URL", "postgres://alice:alice-pass@pooler.fly.dev:5432/default_db"), stdout.String())
	})

	// A user whose access comes from SQL grants isn't limited by the list,
	// so attach can't tell whether the URL connects and goes ahead.
	for name, user := range map[string]flaps.ManagedPostgresUser{
		"no built-in role attaches":   {Username: "alice", Roles: []string{"analytics"}},
		"custom not limited attaches": {Username: "alice", Role: flaps.ManagedPostgresUserRoleCustom, Roles: []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, stdout, _, flags := attachTestContext(t)
			addAttachFlags(flags)
			require.NoError(t, flags.Set("username", "alice"))
			require.NoError(t, flags.Set("database", "appdb"))
			flapsClient := minimalAttachFlapsClient(t)
			flapsClient.ListManagedPostgresUsersWithSupportFunc = func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
				return flaps.ManagedPostgresUserList{Users: []flaps.ManagedPostgresUser{user}}, nil
			}
			ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
			ctx = mpgv2.NewContextWithClient(ctx, minimalAttachLegacyClient())

			require.NoError(t, RunAttach(ctx, "mpg-123"))
			require.Equal(t, wantSecretOutput("my-app", "DATABASE_URL", "postgres://alice:alice-pass@pooler.fly.dev:5432/appdb"), stdout.String())
		})
	}
}

// The attach database picker offers a limited user only its databases, and
// any other user every database plus creating a new one.
func TestAttachDatabaseChoices(t *testing.T) {
	for _, tt := range []struct {
		name          string
		user          *mpgv2.User
		wantDatabases []string
		wantCreate    bool
	}{
		{name: "new user", wantDatabases: []string{"app1", "app2"}, wantCreate: true},
		{name: "limited", user: &mpgv2.User{Name: "alice", Role: "custom", DatabasesLimited: true, Databases: []string{"app2"}}, wantDatabases: []string{"app2"}},
		{name: "unlimited", user: &mpgv2.User{Name: "alice", Role: "writer"}, wantDatabases: []string{"app1", "app2"}, wantCreate: true},
		{name: "no built-in role", user: &mpgv2.User{Name: "alice", Roles: []string{"analytics"}}, wantDatabases: []string{"app1", "app2"}, wantCreate: true},
		{name: "custom not limited", user: &mpgv2.User{Name: "alice", Role: "custom"}, wantDatabases: []string{"app1", "app2"}, wantCreate: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			listed := false
			flapsClient := &mock.FlapsClient{ListManagedPostgresDatabasesFunc: func(_ context.Context, id string) ([]flaps.ManagedPostgresDatabase, error) {
				listed = true
				require.Equal(t, "mpg-123", id)

				return []flaps.ManagedPostgresDatabase{{Name: "app1"}, {Name: "app2"}}, nil
			}}

			databases, canCreate, err := attachDatabaseChoices(context.Background(), flapsClient, &mock.MpgV2Client{}, "mpg-123", tt.user)
			require.NoError(t, err)
			require.Equal(t, tt.wantDatabases, databases)
			require.Equal(t, tt.wantCreate, canCreate)
			// A limited user's choices come from the user, not the cluster.
			require.Equal(t, tt.wantCreate, listed)
		})
	}

	t.Run("list failure", func(t *testing.T) {
		flapsClient := &mock.FlapsClient{ListManagedPostgresDatabasesFunc: func(context.Context, string) ([]flaps.ManagedPostgresDatabase, error) {
			return nil, &flaps.FlapsError{ResponseStatusCode: 503, OriginalError: errors.New("service unavailable")}
		}}

		_, _, err := attachDatabaseChoices(context.Background(), flapsClient, &mock.MpgV2Client{}, "mpg-123", nil)
		require.EqualError(t, err, "failed to list databases: service unavailable")
	})
}

// Without -u, attach uses the cluster's default credentials. That user can
// be limited to some databases too, so it gets the same checks, and a users
// list failure stops attach before it writes the secret.
func TestRunAttach_limitedDefaultUser(t *testing.T) {
	for _, tt := range []struct {
		name           string
		databases      []string
		database       string
		listErr        error
		wantURI        string
		wantErr        string
		wantSuggestion string
	}{
		{name: "database in its list", databases: []string{"app1", "appdb"}, database: "appdb", wantURI: "postgres://default_user:default-pass@pooler.fly.dev:5432/appdb"},
		{name: "cluster default in its list", databases: []string{"default_db"}, wantURI: "postgres://default_user:default-pass@pooler.fly.dev:5432/default_db"},
		{
			name:           "database outside its list",
			databases:      []string{"app1"},
			database:       "appdb",
			wantErr:        "user default_user can't connect to database appdb; it is limited to app1",
			wantSuggestion: "Pick one of those with --database, or change its databases with fly mpg users set-databases.",
		},
		{
			name:           "cluster default outside its list",
			databases:      []string{"app1"},
			wantErr:        "user default_user can't connect to database default_db; it is limited to app1",
			wantSuggestion: "Pick one of those with --database, or change its databases with fly mpg users set-databases.",
		},
		{name: "no databases left", wantErr: "user default_user can't connect to any database; give it some with fly mpg users set-databases"},
		{
			name:    "list failure says why",
			listErr: &flaps.FlapsError{ResponseStatusCode: 503, OriginalError: errors.New("service unavailable")},
			wantErr: "couldn't check default_user's database limits: service unavailable",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stdout, _, flags := attachTestContext(t)
			addAttachFlags(flags)
			if tt.database != "" {
				require.NoError(t, flags.Set("database", tt.database))
			}

			var created []createdSecret
			flapsClient := minimalAttachFlapsClient(t)
			flapsClient.NewRequestFunc = recordingCreateSecretAPI(t, &created)
			flapsClient.ListManagedPostgresUsersWithSupportFunc = func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
				if tt.listErr != nil {
					return flaps.ManagedPostgresUserList{}, tt.listErr
				}

				// alice has no databases; only the default user's limits count.
				return flaps.ManagedPostgresUserList{Users: []flaps.ManagedPostgresUser{
					{Username: "alice", Role: flaps.ManagedPostgresUserRoleCustom, Roles: []string{}, DatabasesLimited: true},
					{Username: "default_user", Role: flaps.ManagedPostgresUserRoleCustom, Roles: []string{}, DatabasesLimited: true, Databases: tt.databases},
				}}, nil
			}
			ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
			ctx = mpgv2.NewContextWithClient(ctx, minimalAttachLegacyClient())

			err := RunAttach(ctx, "mpg-123")
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				require.Equal(t, tt.wantSuggestion, flyerr.GetErrorSuggestion(err))
				require.Empty(t, created)
				require.Empty(t, stdout.String())

				return
			}
			require.NoError(t, err)
			require.Len(t, created, 1)
			require.Equal(t, tt.wantURI, created[0].Value)
			require.Equal(t, wantSecretOutput("my-app", "DATABASE_URL", tt.wantURI), stdout.String())
		})
	}
}
