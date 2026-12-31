package cli_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Khan/genqlient/graphql"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/launchdarkly"
	"github.com/superfly/flyctl/internal/metrics"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	flygraphql "github.com/superfly/graphql"
	"github.com/superfly/macaroon"
	"github.com/superfly/macaroon/flyio"
)

type criticalCommandCase struct {
	Name                         string
	Args                         []string
	Mode, App, EnvApp, ConfigApp string
	Code, LookupStatus           int
	Output, Error                string
	StderrContains               []string
}

func TestCriticalCommandsCLI(t *testing.T) {
	const memory = "aborted: could not reserve resource for machine: insufficient memory available to fulfill request on the current host."
	const recovery = memory + "\nFind the source volume with `flyctl volumes list -a example`." +
		"\nFork a copy with `flyctl volumes fork VOLUME_ID -a example`." +
		"\nA snapshot may be missing the latest writes."
	cases := []criticalCommandCase{
		{Name: "config save creates a new file", Args: []string{"config", "save", "-a", "example", "--config", "myconf.toml"}, Mode: "config-save", App: "example", EnvApp: "env-app", ConfigApp: "cfg-app", Output: "myconf.toml"},
		{Name: "config save uses FLY_APP for a new extensionless file", Args: []string{"config", "save", "-c", "myconf"}, Mode: "config-save", App: "env-app", EnvApp: "env-app", Output: "myconf"},
		{Name: "config show still requires its input", Args: []string{"config", "show", "-a", "example", "-c", "myconf.toml"}, Code: 1, Error: "config file not found at specified path: myconf.toml"},
		{Name: "start preserves volume recovery advice", Args: []string{"machine", "start", "one", "-a", "example"}, Mode: "start-volume", Code: 1, Error: recovery},
		{Name: "start without volume recovery advice", Args: []string{"machine", "start", "one", "-a", "example"}, Mode: "start-volume", Code: 1, Error: memory},
		{Name: "start with a volume succeeds", Args: []string{"machine", "start", "one", "-a", "example"}, Mode: "start-volume", Output: "one has been started"},
		{Name: "restart argument overrides environment", Args: []string{"apps", "restart", "requested"}, Mode: "lookup-refused", App: "requested", EnvApp: "env-app", ConfigApp: "cfg-app", Code: 1, Error: `Selected app "requested" (command argument).`},
		{Name: "deploy manifest EOF recovery", Args: []string{"deploy", "--from-manifest", "deploy.json"}, Mode: "eof-manifest", ConfigApp: "cfg-app", Code: 1},
		{Name: "deploy TLS handshake EOF recovery", Args: []string{"deploy", "--app", "example"}, Mode: "tls-eof-recovered", ConfigApp: "example", Code: 1},
		{Name: "deploy TLS EOF then partial headers", Args: []string{"deploy", "--app", "example"}, Mode: "tls-eof-partial", ConfigApp: "example", Code: 1},
		{Name: "deploy TLS EOF then unauthorized", Args: []string{"deploy", "--app", "example"}, Mode: "tls-eof-unauthorized", ConfigApp: "example", Code: 1},
		{Name: "deploy uses manifest app over config", Args: []string{"deploy", "--from-manifest", "deploy.json"}, Mode: "lookup-refused", App: "manifest-app", ConfigApp: "cfg-app", Code: 1, Error: `Selected app "manifest-app" (--from-manifest).`},
		{Name: "machine start timeout", Args: []string{"machine", "start", "one", "--app", "example"}, Mode: "timeout-machine", Code: 1, Error: "Machine lookup. In PowerShell, run `Test-NetConnection api.machines.dev -Port 443`"},
		{Name: "ssh refused on selected app", Args: []string{"ssh", "console", "--app", "flag-app", "--access-token", "flag-fixture"}, Mode: "lookup-refused", App: "flag-app", EnvApp: "env-app", ConfigApp: "cfg-app", Code: 1, Error: `Selected app "flag-app" (--app).
--access-token overrides your saved login.`},
		{Name: "saved login refused on configured app", Args: []string{"machine", "run", "example.invalid/image"}, Mode: "saved-refused", App: "cfg-app", ConfigApp: "cfg-app", Code: 1, Error: `Selected app "cfg-app" (app configuration).
Using your saved login.`},
		{Name: "secret write refused after lookup", Args: []string{"secrets", "set", "PASSWORD=private-value", "--stage"}, Mode: "write-refused", App: "env-app", EnvApp: "env-app", ConfigApp: "cfg-app", Code: 1, Error: `Selected app "env-app" (FLY_APP).
FLY_ACCESS_TOKEN overrides your saved login.`},
		{Name: "shell creation refused", Args: []string{"machine", "run", "--shell", "--org", "owner"}, Mode: "shell-create", Code: 1, Error: "Creating an interactive shell app"},
		{Name: "shell status refused", Args: []string{"machine", "run", "--shell", "--org", "owner"}, Mode: "shell-wait", Code: 1, Error: "Created the interactive shell app"},
		{Name: "existing shell lookup refused", Args: []string{"machine", "run", "--shell", "--org", "owner"}, Mode: "shell-get", App: "flyctl-interactive-shells-private-org-id-1", Code: 1, Error: "Using an interactive shell app."},
		{Name: "app creation refused", Args: []string{"apps", "create", "new-app", "--org", "owner"}, Mode: "create-refused", App: "new-app", Code: 1, Error: `Creating app "new-app" (command argument) in organization "owner".
FLY_API_TOKEN overrides your saved login.`},
		{Name: "status refused after creation", Args: []string{"apps", "create", "new-app", "--org", "owner"}, Mode: "wait-refused", App: "new-app", Code: 1, Error: `Created app "new-app", but couldn't read its status.`},
		{Name: "JSON read refused after creation", Args: []string{"apps", "create", "--name", "new-app", "--org", "owner", "--json"}, Mode: "json-refused", App: "new-app", Code: 1, Error: `Created app "new-app" (--name), but couldn't read its details.
FLY_ACCESS_TOKEN overrides your saved login.`},
		{Name: "JSON read not found after creation", Args: []string{"apps", "create", "new-app", "--org", "owner", "--json"}, Mode: "json-missing", App: "new-app", Code: 1, Error: "failed to run get_app: unauthorized"},
		{Name: "token expired", Args: []string{"ssh", "console", "-a", "app"}, Mode: "lookup-error", App: "app", LookupStatus: http.StatusForbidden, Code: 1, Error: "unauthorized: token expired"},
		{Name: "invalid token", Args: []string{"ssh", "console", "-a", "app"}, Mode: "lookup-error", App: "app", LookupStatus: http.StatusUnauthorized, Code: 1, Error: "unauthorized"},
		{Name: "missing app", Args: []string{"ssh", "console", "-a", "app"}, Mode: "lookup-error", App: "app", LookupStatus: http.StatusNotFound, Code: 1, Error: "unauthorized"},
		{Name: "server failure", Args: []string{"ssh", "console", "-a", "app"}, Mode: "lookup-error", App: "app", LookupStatus: http.StatusServiceUnavailable, Code: 1, Error: "unauthorized"},
		{Name: "ssh stops before app lookup when discharge fails", Args: []string{"ssh", "console", "-a", "fixture"}, Mode: "ssh-discharge", Code: 1, Error: "fixture discharge unavailable"},
		{Name: "revoke succeeds", Args: []string{"tokens", "revoke", "one", "two"}, Mode: "revoke", Output: "2 tokens revoked"},
		{Name: "revoke all fail", Args: []string{"tokens", "revoke", "one", "two"}, Mode: "revoke-all-fail", Code: 1, Error: "failed to revoke 2 of 2 tokens"},
		{Name: "revoke partially fails", Args: []string{"tokens", "revoke", "one", "two"}, Mode: "revoke-partial", Code: 1, Output: "1 tokens revoked", Error: "failed to revoke 1 of 2 tokens"},
		{Name: "volume flag overrides env and config", Args: []string{"vol", "rm", "vol_one", "--yes", "--app", "flag-app"}, Mode: "volume", App: "flag-app", EnvApp: "env-app", ConfigApp: "config-app", Output: "Destroyed volume ID: vol_one"},
		{Name: "volume env overrides config", Args: []string{"volume", "destroy", "vol_one", "-y"}, Mode: "volume", App: "env-app", EnvApp: "env-app", ConfigApp: "config-app", Output: "Destroyed volume ID: vol_one"},
		{Name: "volume uses config", Args: []string{"volumes", "destroy", "vol_one", "-y"}, Mode: "volume", App: "config-app", ConfigApp: "config-app", Output: "Destroyed volume ID: vol_one"},
		{Name: "volume infers app", Args: []string{"volumes", "destroy", "vol_one", "-y"}, Mode: "volume-infer", App: "inferred-app", Output: "Destroyed volume ID: vol_one"},
		{Name: "volume update rejects empty ID", Args: []string{"volumes", "update", ""}, Code: 1, Error: "volume ID required"},
		{Name: "volume update rejects empty ID even with an app", Args: []string{"volumes", "update", "", "--app", "example"}, Code: 1, Error: "volume ID required"},
		{Name: "volume update infers app", Args: []string{"volumes", "update", "vol_one", "--snapshot-retention", "10"}, Mode: "volume-infer", App: "inferred-app", Output: "vol_one"},
		{Name: "volume update env overrides config", Args: []string{"volumes", "update", "vol_one", "--snapshot-retention", "10"}, Mode: "volume", App: "env-app", EnvApp: "env-app", ConfigApp: "config-app", Output: "vol_one"},
		{Name: "secrets stage flag reaches handler", Args: []string{"secrets", "set", "PASSWORD=private-value", "--stage", "--app", "flag-app"}, Mode: "secrets", App: "flag-app", EnvApp: "env-app", ConfigApp: "config-app", Output: "Secrets have been staged"},
		{Name: "deploy token flags reach API", Args: []string{"tokens", "create", "deploy", "--app", "flag-app", "--expiry", "30m", "--name", "CI job", "--json"}, Mode: "create", App: "flag-app", EnvApp: "env-app", ConfigApp: "config-app", Output: "issued-token"},
		{Name: "apps require confirmation", Args: []string{"apps", "destroy", "production"}, Code: 1, Error: "yes flag must be specified"},
		{Name: "apps require names", Args: []string{"apps", "destroy", "--yes"}, Code: 1, Error: "no app names provided"},
		{Name: "volumes require target", Args: []string{"volumes", "destroy", "--yes"}, Code: 1, Error: "volume ID or app required"},
		{Name: "tokens require IDs", Args: []string{"tokens", "revoke"}, Code: 1, Error: "no token IDs"},
		{Name: "set requires arguments", Args: []string{"secrets", "set"}, Code: 1, Error: "requires at least 1 arg"},
		{Name: "unset requires arguments", Args: []string{"secrets", "unset"}, Code: 1, Error: "requires at least 1 arg"},
		{Name: "invalid expiry rejected", Args: []string{"tokens", "create", "deploy", "--expiry", "tomorrow"}, Code: 1, Error: "invalid argument", StderrContains: []string{"tomorrow", "--expiry", "duration"}},
		{Name: "unknown flag rejected", Args: []string{"volumes", "destroy", "--definitely-invalid"}, Code: 1, Error: "unknown flag"},
	}
	for _, args := range [][]string{{"ssh", "console"}, {"deploy"}} {
		lookupArgs := append(args, "--app", "example")
		cases = append(cases,
			criticalCommandCase{Name: args[0] + " EOF normal", Args: args, ConfigApp: "example", Mode: "eof-normal", Code: 1},
			criticalCommandCase{Name: args[0] + " EOF once", Args: args, ConfigApp: "example", Mode: "eof-once", Code: 1},
			criticalCommandCase{Name: args[0] + " EOF recovery", Args: args, ConfigApp: "example", Mode: "eof-recovered", Code: 1},
			criticalCommandCase{Name: args[0] + " EOF failure", Args: args, ConfigApp: "example", Mode: "eof-failed", Code: 1},
			criticalCommandCase{Name: args[0] + " DNS recovery", Args: args, ConfigApp: "example", Mode: "dns-recovered", Code: 1},
			criticalCommandCase{Name: args[0] + " DNS failure", Args: args, ConfigApp: "example", Mode: "dns-failed", Code: 1},
			criticalCommandCase{Name: args[0] + " app timeout", Args: lookupArgs, ConfigApp: "example", Mode: "timeout-app", Code: 1, Error: "app lookup. In PowerShell, run `Test-NetConnection api.machines.dev -Port 443`"},
			criticalCommandCase{Name: args[0] + " organization timeout", Args: lookupArgs, ConfigApp: "example", Mode: "timeout-org", Code: 1, Error: "organization lookup. In PowerShell, run `Test-NetConnection api.fly.io -Port 443`"},
		)
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			// Each case has its own process and directory.
			t.Parallel()
			// Metrics and client initialization keep process-wide state. Run a
			// fresh CLI process, as users do, instead of resetting those globals.
			data, err := json.Marshal(tc)
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCriticalCommandProcess$")
			cmd.Dir = t.TempDir()
			switch tc.Mode {
			case "ssh-discharge":
				writeUnavailableDischargeLogin(t, filepath.Join(cmd.Dir, "config"))
			case "saved-refused":
				writeSavedLogin(t, filepath.Join(cmd.Dir, "config"), "saved-fixture")
			}
			cmd.Env = append(os.Environ(), "FLYCTL_CRITICAL_COMMAND_TEST="+string(data))
			var stdout, stderr strings.Builder
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err = cmd.Run()
			output := "stdout:\n" + stdout.String() + "\nstderr:\n" + stderr.String()
			code := 0
			if err != nil {
				var exit *exec.ExitError
				require.ErrorAs(t, err, &exit, "%s", output)
				code = exit.ExitCode()
			}
			require.Contains(t, stderr.String(), "CLI_CHECKS_PASSED", "helper assertions failed: %s", output)
			require.Equal(t, tc.Code, code, "%s", output)
			// Results belong on stdout and failures on stderr; scripts rely
			// on which stream each one arrives on.
			if tc.Output != "" {
				require.Contains(t, stdout.String(), tc.Output)
				require.NotContains(t, stderr.String(), tc.Output)
			}
			if tc.Error != "" {
				require.Contains(t, stderr.String(), tc.Error)
				require.NotContains(t, stdout.String(), tc.Error)
			}
			for _, part := range tc.StderrContains {
				require.Contains(t, stderr.String(), part)
			}
		})
	}
}

func writeUnavailableDischargeLogin(t *testing.T, dir string) {
	t.Helper()
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"error":"fixture discharge unavailable"}`)
	}))
	t.Cleanup(endpoint.Close)
	perm, err := macaroon.New([]byte("fixture"), flyio.LocationPermission, macaroon.NewSigningKey())
	require.NoError(t, err)
	require.NoError(t, perm.Add3P(macaroon.NewEncryptionKey(), endpoint.URL))
	token, err := perm.String()
	require.NoError(t, err)

	writeSavedLogin(t, dir, token)
}

func writeSavedLogin(t *testing.T, dir, token string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0700))
	saved := fmt.Sprintf("access_token: %q\nlast_login: %s\n", token, time.Now().UTC().Format(time.RFC3339))
	require.NoError(t, os.WriteFile(filepath.Join(dir, config.FileName), []byte(saved), 0600))
}

func TestCriticalCommandProcess(t *testing.T) {
	data := os.Getenv("FLYCTL_CRITICAL_COMMAND_TEST")
	if data == "" {
		t.Skip("subprocess helper")
	}
	var tc criticalCommandCase
	require.NoError(t, json.Unmarshal([]byte(data), &tc))
	dir, err := os.Getwd()
	require.NoError(t, err)
	t.Setenv("FLY_CONFIG_DIR", filepath.Join(dir, "config"))
	t.Setenv("FLY_ACCESS_TOKEN", "test-token")
	t.Setenv("FLY_API_TOKEN", "")
	if tc.Mode == "create-refused" {
		require.NoError(t, os.Unsetenv("FLY_ACCESS_TOKEN"))
		t.Setenv("FLY_API_TOKEN", "api-fixture")
	}
	if tc.Mode == "ssh-discharge" || tc.Mode == "saved-refused" {
		// An explicitly empty FLY_ACCESS_TOKEN masks FLY_API_TOKEN.
		t.Setenv("FLY_ACCESS_TOKEN", "")
		t.Setenv("FLY_API_TOKEN", "masked-fixture")
	}
	t.Setenv("FLY_APP", tc.EnvApp)
	t.Setenv("FLY_ORG", "")
	t.Setenv("FLY_ORGANIZATION", "")
	t.Setenv("FLY_NO_UPDATE_CHECK", "1")
	t.Setenv("FLY_UPDATE_CHECK", "0")
	t.Setenv("FLY_NO_INCIDENTS_CHECK", "1")
	t.Setenv("FLY_INCIDENTS_CHECK", "0")
	t.Setenv("FLY_SEND_METRICS", "0")
	t.Setenv("FLY_NO_PROMPT", "1")
	t.Setenv("NO_COLOR", "1")
	t.Setenv("FLY_JSON", "0")
	if tc.ConfigApp != "" {
		require.NoError(t, os.WriteFile("fly.toml", []byte("app = '"+tc.ConfigApp+"'\n"), 0600))
	}
	if tc.Args[0] == "deploy" {
		manifest := `{"AppName":"manifest-app"}`
		if tc.Mode == "eof-manifest" {
			manifest = `{"AppName":"example","config":{"app":"example"},"deployment_image":"example.invalid/image"}`
		}
		require.NoError(t, os.WriteFile("deploy.json", []byte(manifest), 0600))
	}
	ctx := metrics.WithDisableFlushMetrics(t.Context())
	mutations, inferred := 0, 0
	var revoked []string
	jsonRead := tc.Mode == "json-refused" || tc.Mode == "json-missing"
	lookups := 0
	client := &mock.Client{
		GetAppFunc: func(_ context.Context, name string) (*fly.App, error) {
			require.True(t, jsonRead)
			require.Equal(t, tc.App, name)
			lookups++
			code := "UNAUTHORIZED"
			if tc.Mode == "json-missing" {
				code = "NOT_FOUND"
			}

			return nil, fmt.Errorf("failed to run get_app: %w", &flygraphql.GraphQLError{
				Message: "unauthorized", Extensions: flygraphql.GraphQLErrorExtensions{Code: code},
			})
		},
		AuthenticatedFunc: func() bool { return true },
		RevokeLimitedAccessTokenFunc: func(_ context.Context, id string) error {
			revoked = append(revoked, id)
			if tc.Mode == "revoke-all-fail" || (tc.Mode == "revoke-partial" && id == "two") {
				return errors.New("permission denied")
			}
			return nil
		},
		GetAppNameFromVolumeFunc: func(_ context.Context, id string) (*string, error) {
			inferred++
			require.Equal(t, "vol_one", id)
			return fly.Pointer(tc.App), nil
		},
		GenqClientFunc: func() graphql.Client {
			return mock.GraphQLClient(func(_ context.Context, req *graphql.Request, resp *graphql.Response) error {
				if tc.Mode == "config-save" {
					require.Equal(t, "FlyctlConfigCurrentRelease", req.OpName)

					return json.Unmarshal([]byte(`{"app":{"currentReleaseUnprocessed":{"configDefinition":{"primary_region":"ord"}}}}`), resp.Data)
				}
				mutations++
				require.Equal(t, "CreateLimitedAccessToken", req.OpName)
				vars, err := json.Marshal(req.Variables)
				require.NoError(t, err)
				require.JSONEq(t, `{"name":"CI job","organizationId":"org-42","profile":"deploy","profileParams":{"app_id":"flag-app"},"expiry":"30m0s"}`, string(vars))

				return json.Unmarshal([]byte(`{"createLimitedAccessToken":{"limitedAccessToken":{"tokenHeader":"issued-token"}}}`), resp.Data)
			})
		},
	}
	ctx = flyutil.NewContextWithClient(ctx, client)
	closures, eofLookup := map[string]int32{"eof-normal": 0, "eof-once": 1, "eof-recovered": 3, "eof-manifest": 3, "eof-failed": 4}[tc.Mode]
	tlsEOF := strings.HasPrefix(tc.Mode, "tls-eof-")
	var requests, machineLists, tlsDials atomic.Int32
	var server *httptest.Server
	appLookup := eofLookup || tlsEOF || tc.Mode == "dns-recovered" || tc.Mode == "dns-failed"
	orgLookups := 0
	ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{ListOrganizationsFunc: func(_ context.Context, _ bool) ([]uiex.Organization, error) {
		require.Contains(t, []string{"create-refused", "wait-refused", "json-refused", "json-missing", "shell-create", "shell-wait", "shell-get"}, tc.Mode)
		return []uiex.Organization{{Slug: "owner", ID: "private-org-id", InternalNumericID: 42}}, nil
	}, GetOrganizationFunc: func(_ context.Context, slug string) (*uiex.Organization, error) {
		require.Equal(t, "owner", slug)
		if appLookup {
			orgLookups++
			if eofLookup || tlsEOF {
				// An EOF from the next operation must not restart the command.
				return nil, fmt.Errorf("reached organization lookup: %w", io.EOF)
			}

			return nil, errors.New("reached organization lookup")
		}

		return &uiex.Organization{ID: "org-42"}, nil
	}})
	refused := &flaps.FlapsError{OriginalError: errors.New("unauthorized"), ResponseStatusCode: http.StatusForbidden}
	var created string
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		ListAppsFunc: func(_ context.Context, req flaps.ListAppsRequest) ([]flaps.App, error) {
			require.True(t, strings.HasPrefix(tc.Mode, "shell-"))
			require.Equal(t, "owner", req.OrgSlug)
			if tc.Mode == "shell-get" {
				return []flaps.App{{Name: tc.App}}, nil
			}

			return nil, nil
		},
		CreateAppFunc: func(_ context.Context, req flaps.CreateAppRequest) (*flaps.App, error) {
			if strings.HasPrefix(tc.Mode, "shell-") {
				require.Contains(t, req.Name, "private-org-id")
			} else {
				require.Equal(t, tc.App, req.Name)
			}
			require.Equal(t, "owner", req.Org)
			mutations++
			if tc.Mode == "wait-refused" || tc.Mode == "shell-wait" || jsonRead {
				created = req.Name
				return &flaps.App{Name: req.Name}, nil
			}

			return nil, refused
		},
		WaitForAppFunc: func(_ context.Context, name string) error {
			require.NotEmpty(t, created)
			require.Equal(t, created, name)
			lookups++
			if jsonRead {
				return nil
			}

			return refused
		},
		GetAppFunc: func(_ context.Context, name string) (*flaps.App, error) {
			if tc.Mode == "ssh-discharge" {
				t.Fatal("ssh attempted a Machines app lookup after discharge failed")
			}
			require.Equal(t, tc.App, name)
			lookups++
			switch tc.Mode {
			case "lookup-refused", "saved-refused", "shell-get":
				return nil, refused
			case "lookup-error":
				return nil, &flaps.FlapsError{OriginalError: errors.New(tc.Error), ResponseStatusCode: tc.LookupStatus}
			}

			return &flaps.App{Name: name, Status: "deployed", Organization: flaps.AppOrganizationInfo{Slug: "owner"}}, nil
		},
		DeleteVolumeFunc: func(_ context.Context, app, id string) (*fly.Volume, error) {
			mutations++
			require.Equal(t, tc.App, app)
			require.Equal(t, "vol_one", id)
			return &fly.Volume{ID: id, Name: "data"}, nil
		},
		UpdateVolumeFunc: func(_ context.Context, app, id string, req fly.UpdateVolumeRequest) (*fly.Volume, error) {
			mutations++
			require.Equal(t, tc.App, app)
			require.Equal(t, "vol_one", id)
			require.Equal(t, fly.Pointer(10), req.SnapshotRetention)
			return &fly.Volume{ID: id, Name: "data"}, nil
		},
		UpdateAppSecretsFunc: func(_ context.Context, app string, values map[string]*string) (*fly.UpdateAppSecretsResp, error) {
			mutations++
			require.Equal(t, tc.App, app)
			require.Equal(t, map[string]*string{"PASSWORD": fly.Pointer("private-value")}, values)
			if tc.Mode == "write-refused" {
				return nil, refused
			}

			return &fly.UpdateAppSecretsResp{Version: 42}, nil
		},
	})
	if appLookup {
		t.Setenv("FLY_FLAPS_BASE_URL", "")
		t.Setenv("LOG_LEVEL", "trace") // Keep workflow spans in the test process.
		client.GetCurrentUserFunc = func(context.Context) (*fly.User, error) {
			require.NotEqual(t, "dns-failed", tc.Mode)
			require.NotEqual(t, "eof-failed", tc.Mode)
			return &fly.User{}, nil
		}
		ctx = launchdarkly.NewContextWithClient(ctx, &launchdarkly.Client{})
		// Keep the real client and retry policies. Stop at the first
		// organization lookup or Machine list after the app lookup.
		transport := appLookupTransport(func(r *http.Request) (*http.Response, error) {
			lookups++
			require.Equal(t, http.MethodGet, r.Method)
			require.Equal(t, "https://api.machines.dev/v1/apps/example", r.URL.String())
			if lookups == 1 || tc.Mode == "dns-failed" {
				dns := &net.DNSError{Name: r.URL.Hostname(), Err: "no such host", IsNotFound: true}
				if lookups == 2 {
					dns.Server = "192.0.2.2:53"
				}
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: dns}
			}
			body := `{"name":"example","organization":{"slug":"owner","internal_numeric_id":42}}`

			return &http.Response{Request: r, StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		opts := flaps.NewClientOpts{Tokens: tokens.Parse("test-token"), Transport: transport}
		if eofLookup || tlsEOF {
			server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.Mode == "eof-manifest" && r.Method == http.MethodGet && r.URL.Path == "/v1/apps/example/machines" {
					machineLists.Add(1)
					http.Error(w, `{"error":"reached Machine list"}`, http.StatusBadRequest)
					return
				}
				if r.Method != http.MethodGet || r.URL.RequestURI() != "/v1/apps/example" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if tc.Mode == "tls-eof-partial" {
					requests.Add(1)
					conn, _, err := http.NewResponseController(w).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 30\r\n")
					conn.Close()

					return
				}
				if tc.Mode == "tls-eof-unauthorized" {
					requests.Add(1)
					http.Error(w, `{"error":"unauthorized"}`, http.StatusForbidden)
					return
				}
				if requests.Add(1) <= closures {
					conn, _, err := http.NewResponseController(w).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					conn.Close()

					return
				}
				fmt.Fprint(w, `{"name":"example","organization":{"slug":"owner","internal_numeric_id":42}}`)
			}))
			// Exercise the default Machines API URL while keeping every dial local.
			tr := server.Client().Transport.(*http.Transport)
			tr.TLSClientConfig.ServerName = server.Certificate().DNSNames[0]
			tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				if addr != "api.machines.dev:443" {
					return nil, fmt.Errorf("unexpected dial to %s", addr)
				}
				tlsClosures := int32(3)
				if tc.Mode == "tls-eof-partial" {
					tlsClosures = 2
				}
				if tlsEOF && tlsDials.Add(1) <= tlsClosures {
					client, peer := net.Pipe()
					go func() {
						defer peer.Close()
						var hello [4096]byte
						_, _ = peer.Read(hello[:])
					}()

					return client, nil
				}

				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			}
			opts.Transport = tr
		}
		flapsClient, err := flapsutil.NewClientWithOptions(ctx, opts)
		require.NoError(t, err)
		ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
	}
	const machinePath = "/v1/apps/example/machines/one"
	var startRequests []string
	if tc.Mode == "start-volume" {
		transport := appLookupTransport(func(r *http.Request) (*http.Response, error) {
			status, body := http.StatusOK, "{}"
			request := r.Method + " " + r.URL.Path
			startRequests = append(startRequests, request)
			switch request {
			case "GET " + machinePath:
				body = `{"id":"one","state":"stopped","host_status":"ok","version":"v1","config":{"mounts":[{"volume":"vol_one","path":"/data"}]}}`
			case "POST " + machinePath + "/lease":
				body = `{"data":{"nonce":"held","version":"v1"}}`
			case "POST " + machinePath + "/start":
				require.Equal(t, []string{"held"}, r.Header[flaps.NonceHeader])
				if tc.Error != "" {
					status, body = http.StatusConflict, fmt.Sprintf(`{"error":%q}`, tc.Error)
				}
			}

			return &http.Response{Request: r, StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		flapsClient, err := flaps.NewWithOptions(ctx, flaps.NewClientOpts{Transport: transport})
		require.NoError(t, err)
		ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
	}
	var timeout lookupTimeoutTransport
	if strings.HasPrefix(tc.Mode, "timeout-") {
		t.Setenv("FLY_FLAPS_BASE_URL", "")
		t.Setenv("FLY_UIEX_BASE_URL", "")
		t.Setenv("LOG_LEVEL", "trace")
		client.GetCurrentUserFunc = func(context.Context) (*fly.User, error) {
			require.Equal(t, "timeout-org", tc.Mode)
			return &fly.User{}, nil
		}
		ctx = launchdarkly.NewContextWithClient(ctx, launchdarkly.NewOrgClient(42))
		timeout.appOK = tc.Mode == "timeout-org"
		token := tokens.Parse("test-token")
		machines, err := flapsutil.NewClientWithOptions(ctx, flaps.NewClientOpts{Tokens: token, Transport: &timeout})
		require.NoError(t, err)
		ctx = flapsutil.NewContextWithClient(ctx, machines)
		orgs, err := uiex.NewWithOptions(ctx, uiex.NewClientOpts{Tokens: token, Transport: &timeout})
		require.NoError(t, err)
		ctx = uiexutil.NewContextWithClient(ctx, orgs)
	}
	stdout, stderr, code := capture(ctx, t, tc.Args...)
	if server != nil {
		server.Close()
	}
	switch tc.Mode {
	case "config-save":
		require.Zero(t, code, stderr)
		cfg, err := appconfig.LoadConfig(tc.Output)
		require.NoError(t, err)
		require.Equal(t, tc.App, cfg.AppName)
		require.Equal(t, "ord", cfg.PrimaryRegion)
	case "start-volume":
		require.Equal(t, []string{
			"GET " + machinePath, "POST " + machinePath + "/lease",
			"POST " + machinePath + "/start", "DELETE " + machinePath + "/lease",
		}, startRequests)
		require.NotContains(t, stdout+stderr, "machine clone")
		if tc.Error != "" {
			require.Empty(t, stdout)
		}
	case "revoke", "revoke-all-fail", "revoke-partial":
		require.Equal(t, []string{"one", "two"}, revoked)
		// Each failed token is named once, and only on stderr.
		failures := map[string]int{"revoke-all-fail": 2, "revoke-partial": 1}[tc.Mode]
		require.Equal(t, failures, strings.Count(stderr, "permission denied"), stderr)
		require.NotContains(t, stdout, "permission denied")
	case "timeout-app", "timeout-org", "timeout-machine":
		const appGET = "GET https://api.machines.dev/v1/apps/example"
		want := map[string][]string{
			"timeout-app":     {appGET},
			"timeout-org":     {appGET, "GET https://api.fly.io/api/v1/organizations/owner"},
			"timeout-machine": {appGET + "/machines/one"},
		}
		require.Equal(t, want[tc.Mode], timeout.requests, stderr)
		require.Zero(t, mutations)
		require.Equal(t, 1, strings.Count(stderr, "Test-NetConnection"), stderr)
		require.NotContains(t, stdout, "Test-NetConnection")
	case "json-refused", "json-missing":
		require.Empty(t, stdout)
		require.Contains(t, stderr, "failed to run get_app: unauthorized")
		require.Equal(t, tc.Mode == "json-refused", strings.Contains(stderr, "FLY_ACCESS_TOKEN"))
		require.NotContains(t, stderr, "test-token")
		require.NotContains(t, stderr, "cannot create another app")
		require.Equal(t, 1, mutations)
		require.Equal(t, 2, lookups)
	case "shell-create", "shell-wait", "shell-get":
		require.Equal(t, 1, strings.Count(stderr, "FLY_ACCESS_TOKEN overrides your saved login."))
		require.NotContains(t, stdout+stderr, "private-org-id")
		require.NotContains(t, stdout+stderr, "test-token")
		require.Equal(t, map[string]int{"shell-create": 1, "shell-wait": 1}[tc.Mode], mutations)
		require.Equal(t, map[string]int{"shell-get": 1, "shell-wait": 1}[tc.Mode], lookups)
	case "eof-manifest":
		require.EqualValues(t, 4, requests.Load(), stderr)
		require.EqualValues(t, 1, machineLists.Load(), stderr)
		require.Contains(t, stderr, "reached Machine list")
		require.Zero(t, mutations)
	case "tls-eof-recovered":
		require.EqualValues(t, 4, tlsDials.Load(), stderr)
		require.EqualValues(t, 1, requests.Load(), stderr)
		require.Equal(t, 1, orgLookups)
		require.Contains(t, stderr, "reached organization lookup: EOF")
		require.Zero(t, mutations)
	case "tls-eof-partial":
		require.EqualValues(t, 3, tlsDials.Load(), stderr)
		require.EqualValues(t, 1, requests.Load(), stderr)
		require.Zero(t, orgLookups)
		require.Zero(t, mutations)
	case "tls-eof-unauthorized":
		require.EqualValues(t, 4, tlsDials.Load(), stderr)
		require.EqualValues(t, 1, requests.Load(), stderr)
		require.Zero(t, orgLookups)
		require.Contains(t, stderr, "unauthorized")
		require.Zero(t, mutations)
	case "eof-normal", "eof-once", "eof-recovered", "eof-failed":
		require.Equal(t, min(closures+1, 4), requests.Load(), "org calls %d: %s", orgLookups, stderr)
		require.Zero(t, mutations)
		if tc.Mode != "eof-failed" {
			require.NotContains(t, stderr, "Retry the command")
			require.Equal(t, 1, orgLookups)
			require.Contains(t, stderr, "reached organization lookup: EOF")
		} else {
			require.Zero(t, orgLookups)
			require.Contains(t, stderr, `looking up app "example": connection closed before a response`)
			require.Equal(t, 1, strings.Count(stderr, "Retry the command"), stderr)
		}
	case "dns-recovered", "dns-failed":
		require.Equal(t, 2, lookups)
		if tc.Mode == "dns-recovered" {
			require.Equal(t, 1, orgLookups)
			require.Contains(t, stderr, "reached organization lookup")
		} else {
			require.Zero(t, orgLookups)
			require.Contains(t, stderr, "on 192.0.2.2:53: no such host")
		}
		require.Zero(t, mutations)
	case "lookup-error":
		require.NotContains(t, stderr, "https://docs.fly.io/security/tokens/")
		require.Equal(t, 1, lookups)
		require.Zero(t, mutations)
	case "lookup-refused", "write-refused", "create-refused", "saved-refused", "wait-refused":
		require.Contains(t, stderr, "unauthorized")
		require.Equal(t, 1, strings.Count(stderr, "https://docs.fly.io/security/tokens/"))
		for _, private := range []string{"private-value", "flag-fixture", "test-token", "saved-fixture", "masked-fixture", "api-fixture"} {
			require.NotContains(t, stdout+stderr, private)
		}
		switch tc.Mode {
		case "create-refused":
			require.Contains(t, stderr, "An app-scoped token cannot create another app.")
			require.Zero(t, lookups)
		case "wait-refused":
			require.Equal(t, 1, lookups)
			require.NotContains(t, stderr, "cannot create another app")
		default:
			require.Equal(t, 1, lookups)
			require.Contains(t, stderr, "Check that the token allows this operation on this app.")
		}
		if tc.Mode == "lookup-refused" || tc.Mode == "saved-refused" {
			require.Zero(t, mutations)
		} else {
			require.Equal(t, 1, mutations)
		}
	case "volume", "volume-infer", "secrets", "create":
		require.Equal(t, 1, mutations)
	default:
		require.Zero(t, mutations)
		require.Empty(t, revoked)
	}
	if tc.Mode == "volume-infer" {
		require.Equal(t, 1, inferred)
	} else {
		require.Zero(t, inferred)
	}
	if tc.Mode == "secrets" {
		require.NotContains(t, stdout+stderr, "private-value")
	}
	fmt.Fprint(os.Stdout, stdout)
	fmt.Fprint(os.Stderr, stderr)
	fmt.Fprintln(os.Stderr, "CLI_CHECKS_PASSED")
	os.Exit(code)
}

type appLookupTransport func(*http.Request) (*http.Response, error)

func (f appLookupTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
