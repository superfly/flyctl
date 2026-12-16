package cmdv1

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/state"
	mpgv1 "github.com/superfly/flyctl/internal/uiex/mpg/v1"
	"github.com/superfly/flyctl/iostreams"
)

const v1AttachURI = "postgres://default_user:default-pass@pooler.fly.dev:5432/default_db"

// v1AttachContext returns a non-interactive context for RunAttach with its
// flags, a v1 cluster with default credentials, and a mock FlapsClient whose
// create-only secrets route is served by handler.
func v1AttachContext(t *testing.T, handler http.HandlerFunc) (context.Context, *bytes.Buffer, *bytes.Buffer, *pflag.FlagSet, *mock.FlapsClient) {
	t.Helper()
	ios, _, stdout, stderr := iostreams.Test()
	t.Setenv("FLY_CONFIG_DIR", t.TempDir())
	flyctl.InitConfig()
	ctx := iostreams.NewContext(context.Background(), ios)
	ctx = appconfig.WithName(ctx, "my-app")
	ctx = state.WithConfigDirectory(ctx, t.TempDir())

	flags := pflag.NewFlagSet("attach-test", pflag.ContinueOnError)
	flags.String("username", "", "")
	flags.String("database", "", "")
	flags.String("variable-name", "", "")
	flags.Bool("hide-connection-string", false, "")
	ctx = flagctx.NewContext(ctx, flags)

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	t.Setenv("FLY_FLAPS_BASE_URL", server.URL)
	client, err := flaps.NewWithOptions(context.Background(), flaps.NewClientOpts{Tokens: tokens.Parse("FlyV1 fake")})
	require.NoError(t, err)

	flapsClient := &mock.FlapsClient{
		NewRequestFunc: client.NewRequest,
		ListAppSecretsFunc: func(context.Context, string, *uint64, bool) ([]fly.AppSecret, error) {
			return nil, nil
		},
		UpdateAppSecretsFunc: func(context.Context, string, map[string]*string) (*fly.UpdateAppSecretsResp, error) {
			t.Fatal("the overwriting setter must not be called")

			return nil, nil
		},
	}
	ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
	ctx = mpgv1.NewContextWithClient(ctx, &mock.MpgV1Client{
		GetManagedClusterByIdFunc: func(context.Context, string) (mpgv1.GetManagedClusterResponse, error) {
			return mpgv1.GetManagedClusterResponse{Credentials: mpgv1.GetManagedClusterCredentialsResponse{
				User:          "default_user",
				Password:      "default-pass",
				DBName:        "default_db",
				ConnectionUri: v1AttachURI,
			}}, nil
		},
	})

	return ctx, stdout, stderr, flags, flapsClient
}

func TestRunAttach_createsSecretWithoutOverwriting(t *testing.T) {
	var paths, values []string
	ctx, stdout, stderr, _, _ := v1AttachContext(t, func(w http.ResponseWriter, r *http.Request) {
		var body fly.SetAppSecretRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		paths = append(paths, r.Method+" "+r.URL.Path)
		values = append(values, body.Value)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"name":"DATABASE_URL","version":7}`)
	})

	require.NoError(t, RunAttach(ctx, "mpg-123"))
	require.Equal(t, []string{"POST /v1/apps/my-app/secrets/DATABASE_URL/create"}, paths)
	require.Equal(t, []string{v1AttachURI}, values)
	require.Equal(t, "\nPostgres cluster mpg-123 is being attached to my-app\n"+
		"The following secret was added to my-app:\n"+
		"  DATABASE_URL="+v1AttachURI+"\n", stdout.String())
	require.Empty(t, stderr.String())
}

func TestRunAttach_secretSetDuringAttach(t *testing.T) {
	ctx, stdout, _, _, _ := v1AttachContext(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":"already_exists"}`)
	})

	err := RunAttach(ctx, "mpg-123")
	require.EqualError(t, err, "app my-app already has DATABASE_URL set. Use 'fly secrets unset DATABASE_URL' to remove it first")
	require.Empty(t, stdout.String())
}

func TestRunAttach_createRouteMissing(t *testing.T) {
	ctx, stdout, _, _, flapsClient := v1AttachContext(t, http.NotFound)
	var updated map[string]*string
	flapsClient.UpdateAppSecretsFunc = func(_ context.Context, _ string, values map[string]*string) (*fly.UpdateAppSecretsResp, error) {
		updated = values

		return &fly.UpdateAppSecretsResp{Version: 3}, nil
	}

	require.NoError(t, RunAttach(ctx, "mpg-123"))
	require.Len(t, updated, 1)
	require.Equal(t, v1AttachURI, *updated["DATABASE_URL"])
	require.Contains(t, stdout.String(), "  DATABASE_URL="+v1AttachURI+"\n")
}

func TestRunAttach_hideConnectionString(t *testing.T) {
	ctx, stdout, stderr, flags, _ := v1AttachContext(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"name":"DATABASE_URL","version":7}`)
	})
	require.NoError(t, flags.Set("hide-connection-string", "true"))

	require.NoError(t, RunAttach(ctx, "mpg-123"))
	require.Equal(t, "\nPostgres cluster mpg-123 is being attached to my-app\n"+
		"The following secret was added to my-app:\n"+
		"  DATABASE_URL\n", stdout.String())
	require.NotContains(t, stdout.String(), "default-pass")
	require.Empty(t, stderr.String())
}

func TestRunAttach_parseErrorHidesPassword(t *testing.T) {
	ctx, _, _, _, _ := v1AttachContext(t, http.NotFound)
	ctx = mpgv1.NewContextWithClient(ctx, &mock.MpgV1Client{
		GetManagedClusterByIdFunc: func(context.Context, string) (mpgv1.GetManagedClusterResponse, error) {
			return mpgv1.GetManagedClusterResponse{Credentials: mpgv1.GetManagedClusterCredentialsResponse{
				ConnectionUri: "postgres://default_user:default-pass@host:notaport/db",
			}}, nil
		},
	})

	err := RunAttach(ctx, "mpg-123")
	require.EqualError(t, err, `failed to parse connection URI: invalid port ":notaport" after host`)
}
