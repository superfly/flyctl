package cmdv2

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flapsutil"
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
}

// minimalAttachFlapsClient returns a mock FlapsClient with all methods needed
// by RunAttach pre-set to succeed or return safe defaults. Callers override
// specific Func fields as needed.
func minimalAttachFlapsClient() *mock.FlapsClient {
	return &mock.FlapsClient{
		ListManagedPostgresUsersFunc: func(_ context.Context, id string) ([]flaps.ManagedPostgresUser, error) {
			return []flaps.ManagedPostgresUser{{Username: "alice", Role: flaps.ManagedPostgresUserRoleWriter}}, nil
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
	_, err := buildConnectionUri("postgres://host:notaport/db", "user", "pass", "database")
	require.Error(t, err)
}

// TestRunAttach_publicSuccess verifies the happy path using all public APIs
func TestRunAttach_publicSuccess(t *testing.T) {
	ctx, stdout, stderr, flags := attachTestContext(t)
	addAttachFlags(flags)
	require.NoError(t, flags.Set("username", "alice"))
	require.NoError(t, flags.Set("database", "appdb"))

	flapsClient := minimalAttachFlapsClient()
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

	ctx = flapsutil.NewContextWithClient(ctx, minimalAttachFlapsClient())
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

	flapsClient := minimalAttachFlapsClient()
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

			var secrets map[string]*string
			flapsClient := minimalAttachFlapsClient()
			flapsClient.UpdateAppSecretsFunc = func(_ context.Context, appName string, values map[string]*string) (*fly.UpdateAppSecretsResp, error) {
				secrets = values

				return &fly.UpdateAppSecretsResp{Version: 1}, nil
			}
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
			require.Contains(t, secrets, "DATABASE_URL")
			require.Equal(t, tt.wantUri, *secrets["DATABASE_URL"])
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

	flapsClient := minimalAttachFlapsClient()
	flapsClient.UpdateAppSecretsFunc = func(_ context.Context, appName string, values map[string]*string) (*fly.UpdateAppSecretsResp, error) {
		require.Contains(t, values, "MY_PG_URL")

		return &fly.UpdateAppSecretsResp{Version: 1}, nil
	}
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
	ctx = mpgv2.NewContextWithClient(ctx, minimalAttachLegacyClient())

	err := RunAttach(ctx, "mpg-123")
	require.NoError(t, err)

	wantUri := "postgres://default_user:default-pass@pooler.fly.dev:5432/default_db"
	require.Equal(t, wantSecretOutput("my-app", "MY_PG_URL", wantUri), stdout.String())
	require.Empty(t, stderr.String())
}

// TestRunAttach_secretAlreadySet verifies that an existing secret prevents overwrite
func TestRunAttach_secretAlreadySet(t *testing.T) {
	ctx, _, _, flags := attachTestContext(t)
	addAttachFlags(flags)

	flapsClient := minimalAttachFlapsClient()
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

	flapsClient := minimalAttachFlapsClient()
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
	ctx = flapsutil.NewContextWithClient(ctx, minimalAttachFlapsClient())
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
	ctx = flapsutil.NewContextWithClient(ctx, minimalAttachFlapsClient())
	ctx = mpgv2.NewContextWithClient(ctx, legacyClient)

	err := RunAttach(ctx, "mpg-123")
	require.ErrorIs(t, err, mpgv2.ErrClusterWaking)
}

// TestRunAttach_checksSecretBeforeWaiting verifies that an app that already
// has the secret is refused before the cluster is looked up, and so woken
func TestRunAttach_checksSecretBeforeWaiting(t *testing.T) {
	ctx, _, _, flags := attachTestContext(t)
	addAttachFlags(flags)

	flapsClient := minimalAttachFlapsClient()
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
	flapsClient := minimalAttachFlapsClient()
	flapsClient.ListManagedPostgresUsersFunc = func(context.Context, string) ([]flaps.ManagedPostgresUser, error) {
		require.Equal(t, 2, calls, "users were listed before the cluster was awake")

		return nil, stop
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

	flapsClient := minimalAttachFlapsClient()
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

	flapsClient := minimalAttachFlapsClient()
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

// TestRunAttach_attachmentResource404DoesNotFallBack verifies that a resource
// 404 (a JSON body from ui-ex identifying a missing resource) from the public
// attachment API is authoritative and does not fall back to the legacy
// client. Attachment creation is warning-only, so the resource error surfaces
// as a warning rather than failing the command.
func TestRunAttach_attachmentResource404DoesNotFallBack(t *testing.T) {
	ctx, _, stderr, flags := attachTestContext(t)
	addAttachFlags(flags)
	require.NoError(t, flags.Set("username", "alice"))
	require.NoError(t, flags.Set("database", "appdb"))

	flapsClient := minimalAttachFlapsClient()
	flapsClient.CreateManagedPostgresAttachmentFunc = func(_ context.Context, id string, req flaps.CreateManagedPostgresAttachmentRequest) (flaps.ManagedPostgresAttachment, error) {
		return flaps.ManagedPostgresAttachment{}, resourceNotFound("Cluster not found")
	}
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)

	legacyCalled := false
	legacyClient := minimalAttachLegacyClient()
	legacyClient.CreateAttachmentFunc = func(_ context.Context, clusterID string, input mpgv2.CreateAttachmentInput) (mpgv2.CreateAttachmentResponse, error) {
		legacyCalled = true

		return mpgv2.CreateAttachmentResponse{}, nil
	}
	ctx = mpgv2.NewContextWithClient(ctx, legacyClient)

	err := RunAttach(ctx, "mpg-123")
	require.NoError(t, err, "attachment failure is warning-only")
	require.False(t, legacyCalled, "legacy CreateAttachment must not be called for a resource 404")
	require.Contains(t, stderr.String(), "Cluster not found")
}

// TestRunAttach_userCredentialsFallback verifies that GetUserCredentials falls back to the
// legacy client on a classified 404. This exercises the full RunAttach flow with the
// username flag set
func TestRunAttach_userCredentialsFallback(t *testing.T) {
	ctx, stdout, stderr, flags := attachTestContext(t)
	addAttachFlags(flags)
	require.NoError(t, flags.Set("username", "alice"))
	require.NoError(t, flags.Set("database", "appdb"))

	flapsClient := minimalAttachFlapsClient()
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

// TestRunAttach_userCredentialsResource404DoesNotFallBack verifies that a
// resource 404 from the public user credentials API is authoritative and
// does not fall back to the legacy client.
func TestRunAttach_userCredentialsResource404DoesNotFallBack(t *testing.T) {
	ctx, _, _, flags := attachTestContext(t)
	addAttachFlags(flags)
	require.NoError(t, flags.Set("username", "alice"))
	require.NoError(t, flags.Set("database", "appdb"))

	flapsClient := minimalAttachFlapsClient()
	flapsClient.GetManagedPostgresUserCredentialsFunc = func(_ context.Context, id, username string) (flaps.ManagedPostgresUserCredentials, error) {
		return flaps.ManagedPostgresUserCredentials{}, resourceNotFound("User not found")
	}
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)

	legacyCalled := false
	legacyClient := minimalAttachLegacyClient()
	legacyClient.GetUserCredentialsFunc = func(_ context.Context, id, username string) (mpgv2.GetUserCredentialsResponse, error) {
		legacyCalled = true

		return mpgv2.GetUserCredentialsResponse{}, nil
	}
	ctx = mpgv2.NewContextWithClient(ctx, legacyClient)

	err := RunAttach(ctx, "mpg-123")
	require.ErrorContains(t, err, "User not found")
	require.False(t, legacyCalled, "legacy GetUserCredentials must not be called for a resource 404")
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
		{
			name:      "resource 404 is authoritative",
			publicErr: resourceNotFound("Cluster not found"),
			wantErr:   "Cluster not found",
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
		{
			name:      "resource 404 is authoritative",
			publicErr: resourceNotFound("Cluster not found"),
			wantErr:   "Cluster not found",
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

			user, err := createUserPublicFirst(ctx, flapsClient, legacyClient, "mpg-123", "newuser", "writer")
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
		{
			name:      "resource 404 is authoritative",
			publicErr: resourceNotFound("Cluster not found"),
			wantErr:   "Cluster not found",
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

	_, err = createUserPublicFirst(context.Background(), flapsClient, &mock.MpgV2Client{}, "mpg-123", "newuser", "writer")
	require.ErrorContains(t, err, "the API returned status 502 for cluster mpg-123")
	require.ErrorContains(t, err, "fly mpg users list mpg-123")
	require.Equal(t, 1, hits)
}
