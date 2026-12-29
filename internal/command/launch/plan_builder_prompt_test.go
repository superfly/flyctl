//go:build !windows

package launch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AlecAivazis/survey/v2/terminal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command/launch/plan"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

func TestTrialAdviceBeforeLaunchPrompt(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "my-app")
	writeFiles(t, dir, djangoApp)
	t.Chdir(dir)
	t.Setenv("FLY_TRACE_COLLECTOR_URL", "127.0.0.1")
	env := newManifestEnv()
	env.org.BillingStatus = uiex.BillingStatusTrialActive
	ctx, _, _ := env.launchContext(t, dir, "--no-deploy", "--no-db", "--no-redis")
	ctx = config.NewContext(ctx, &config.Config{Tokens: tokens.Parse("test-token")})
	ios, out, _ := mock.PromptIO("n\r")
	ios.ErrOut = out
	ctx = iostreams.NewContext(ctx, ios)
	ctx = logger.NewContext(ctx, logger.New(out, logger.Info, false))
	atCreate := errors.New("reached app creation")
	flapsutil.ClientFromContext(ctx).(*mock.FlapsClient).CreateAppFunc = func(context.Context, flaps.CreateAppRequest) (*flaps.App, error) {
		return nil, atCreate
	}
	require.ErrorIs(t, run(ctx), atCreate)
	before, _, found := strings.Cut(out.String(), "Do you want to tweak")
	require.True(t, found)
	require.NotContains(t, before, "has you covered")
	require.Contains(t, before, "Tigris object storage may require a payment method")
	require.Contains(t, before, "--no-object-storage")
	require.NotContains(t, before, "--no-redis")
	require.NotContains(t, before, "Litestream")
	require.Equal(t, 1, strings.Count(out.String(), "/personal/billing"))
}

func TestTrialAddOnsAfterEdit(t *testing.T) {
	env := newManifestEnv()
	env.org.BillingStatus = uiex.BillingStatusTrialActive
	ctx, _, _ := env.launchContext(t, t.TempDir())
	proposed := &plan.LaunchPlan{OrgSlug: env.org.RawSlug}
	proposed.Redis = plan.DefaultRedis(proposed)
	edited := *proposed
	edited.OrgSlug = env.org.Slug
	state := &launchState{LaunchManifest: LaunchManifest{Plan: &edited}, cache: map[string]any{}}
	ios, _, stderr := mock.PromptIO("n\r")
	ctx = iostreams.NewContext(ctx, ios)

	// No second question for the same add-on. A newly selected bucket
	// needs its own warning and a chance to stop before app creation.
	require.NoError(t, state.warnTrialAddOns(ctx, proposed))
	require.Empty(t, stderr.String())
	edited.ObjectStorage = plan.DefaultObjectStorage(&edited)
	require.EqualError(t, state.warnTrialAddOns(ctx, proposed), "launch canceled")
	require.Contains(t, stderr.String(), "Tigris")
	require.NotContains(t, stderr.String(), "Redis")
	require.NotContains(t, stderr.String(), "/billing")
	require.NotContains(t, stderr.String(), "--no-object-storage")
}

func TestLaunchWithoutBlockedManagedPostgres(t *testing.T) {
	for _, tc := range []struct {
		name string
		keys string
	}{
		{"accept", "y\r"},
		{"decline by default", "\r"},
		{"interrupt", "\x03"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newManifestEnv()
			res, err := env.buildManifestFrom(t, "my-app", nil, "--db=mpg", "--no-deploy")
			require.NoError(t, err)
			uiexutil.ClientFromContext(res.ctx).(*mock.UiexClient).GetManagedPostgresLaunchBlockFunc = func(context.Context, string, string) (string, error) {
				return "at_limit", nil
			}
			state, err := stateFromManifest(res.ctx, *res.manifest, res.cache, &recoverableErrorBuilder{})
			require.NoError(t, err)
			ios, out, _ := mock.PromptIO(tc.keys)
			err = state.Launch(iostreams.NewContext(res.ctx, ios))
			assert.Contains(t, out.String(), "Launch the app without the cluster?")
			switch tc.keys {
			case "y\r":
				require.NoError(t, err)
				assert.Len(t, env.created, 1)
				assert.Nil(t, state.Plan.Postgres.ManagedPostgres)
				assert.Contains(t, out.String(), "fly mpg attach")
			case "\r":
				require.ErrorContains(t, err, "cluster limit")
				assert.Empty(t, env.created)
			case "\x03":
				require.ErrorIs(t, err, terminal.InterruptErr)
				assert.Empty(t, env.created)
			}
		})
	}
}

func TestLaunchDirectoryNameConflict(t *testing.T) {
	const taken = `{"error":"Validation failed: Name has already been taken"}`
	conflict := flapsError(422, taken)
	unavailable := flapsError(503, "unavailable")
	for _, tc := range []struct {
		name, answer string
		ci, noPrompt bool
		yes          bool
		failCreate   int
		wantErr      error
	}{
		{name: "accept", answer: "y\r"},
		{name: "decline", answer: "n\r", wantErr: conflict},
		{name: "default", answer: "\r", wantErr: conflict},
		{name: "interrupt", answer: "\x03", wantErr: terminal.InterruptErr},
		{name: "input closed", wantErr: io.EOF},
		{name: "prompts disabled", noPrompt: true, wantErr: conflict},
		{name: "CI with a terminal", answer: "y\r", ci: true, wantErr: conflict},
		{name: "ambiguous first create", failCreate: 1, wantErr: unavailable},
		{name: "ambiguous second create", answer: "y\r", failCreate: 2, wantErr: unavailable},
		{name: "--yes with a name conflict", yes: true},
		{name: "--yes ambiguous first create", yes: true, failCreate: 1, wantErr: unavailable},
		{name: "--yes ambiguous second create", yes: true, failCreate: 2, wantErr: unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "my-app")
			writeFiles(t, dir, dockerfileApp)
			t.Chdir(dir)
			args := []string{"--no-deploy"}
			if tc.yes {
				args = append(args, "--yes")
			}
			ctx, _, _ := newManifestEnv().launchContext(t, dir, args...)
			if tc.ci {
				t.Setenv("CI", "1")
			}
			t.Setenv("FLY_TRACE_COLLECTOR_URL", "127.0.0.1")
			ios, out, stderr := mock.PromptIO("n\r", tc.answer) // Keep the proposed settings.
			ios.SetNeverPrompt(tc.noPrompt)
			ctx = iostreams.NewContext(ctx, ios)
			ctx = config.NewContext(ctx, &config.Config{Tokens: tokens.Parse("test-token")})
			ctx = logger.NewContext(ctx, logger.New(stderr, logger.Info, false))

			// Use the real client to catch a skipped replication wait or a replayed POST.
			var calls []string
			var creates []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					calls = append(calls, r.Method+" "+r.RequestURI)
					if r.URL.Path == "/v1/apps/my-app" || r.URL.Query().Get("wait") == "false" {
						http.Error(w, "app not found", http.StatusNotFound)
					} else {
						_, _ = io.WriteString(w, "{}")
					}

					return
				}
				var req flaps.CreateAppRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					http.Error(w, "invalid request", http.StatusBadRequest)
					return
				}
				calls = append(calls, r.Method+" "+r.RequestURI+" "+req.Name)
				creates = append(creates, req.Name)
				switch {
				case len(creates) == tc.failCreate:
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
				case req.Name == "my-app":
					http.Error(w, taken, http.StatusUnprocessableEntity)
				default:
					_ = json.NewEncoder(w).Encode(flaps.App{Name: req.Name})
				}
			}))
			t.Cleanup(server.Close)
			t.Setenv("FLY_FLAPS_BASE_URL", server.URL)
			client, err := flaps.NewWithOptions(ctx, flaps.NewClientOpts{Tokens: config.Tokens(ctx)})
			require.NoError(t, err)
			api := flapsutil.ClientFromContext(ctx).(*mock.FlapsClient)
			api.GetAppFunc = client.GetApp
			api.AppNameAvailableFunc = client.AppNameAvailable
			api.CreateAppFunc = client.CreateApp
			api.WaitForAppFunc = client.WaitForApp

			err = run(ctx)
			server.Close()
			require.ErrorIs(t, err, tc.wantErr)
			wantPrompt := !tc.yes && !tc.ci && !tc.noPrompt && tc.failCreate != 1
			assert.Equal(t, wantPrompt, strings.Contains(out.String(), "Create a new app with a generated name?"))
			want := []string{"GET /v1/apps/my-app?wait=false", "POST /v1/apps?wait=true my-app"}
			if !tc.yes && tc.failCreate != 1 {
				want = append(want, "GET /v1/apps/my-app")
			}
			if tc.wantErr == nil || tc.failCreate == 2 {
				require.Len(t, creates, 2)
				name := creates[1]
				assert.True(t, strings.HasPrefix(name, "my-app-"), name)
				want = append(want, "GET /v1/apps/"+name+"?wait=false", "POST /v1/apps?wait=true "+name)
				if err == nil {
					want = append(want, "GET /v1/apps/"+name)
					assert.Equal(t, name, loadFlyToml(t, dir).AppName)
				}
			}
			if err != nil {
				assert.NoFileExists(t, filepath.Join(dir, "fly.toml"))
			}
			if tc.wantErr == conflict {
				assert.Contains(t, flyerr.GetErrorSuggestion(err), "--generate-name")
				assert.Contains(t, flyerr.GetErrorSuggestion(err), "--name")
			}
			assert.Equal(t, want, calls)
		})
	}
}

func TestNudgeTowardsDeployInteractive(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answer  string
		wantErr error
	}{
		{name: "accept launching a new app", answer: "y\r"},
		{name: "interrupt", answer: "\x03", wantErr: terminal.InterruptErr},
		{name: "input closed", wantErr: io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, output := interactiveNudgeContext(t, tc.answer)
			taken, free, err := nudgeTowardsDeploy(ctx, "existing-app")

			require.ErrorIs(t, err, tc.wantErr)
			assert.True(t, taken)
			assert.False(t, free, "an existing app must never be reported as free")
			assert.Contains(t, output.String(), "fly deploy")
			assert.Contains(t, output.String(), "Do you still want to launch a new app?")
		})
	}
}

func TestDetermineAppNameInteractive(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answer  string
		wantErr error
	}{
		{name: "accept generates a new name", answer: "y\r"},
		{name: "interrupt stops name selection", answer: "\x03", wantErr: terminal.InterruptErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _ := interactiveNudgeContext(t, tc.answer, "--name", "existing-app")
			var lookups, checked []string
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				GetAppFunc: func(_ context.Context, name string) (*flaps.App, error) {
					lookups = append(lookups, name)

					return &flaps.App{Name: name}, nil
				},
				AppNameAvailableFunc: func(_ context.Context, name string) (bool, error) {
					checked = append(checked, name)

					return true, nil
				},
			})
			name, cause, err := determineAppName(ctx, nil, &appconfig.Config{}, "fly.toml", false)

			require.ErrorIs(t, err, tc.wantErr)
			assert.Equal(t, []string{"existing-app"}, lookups)
			if tc.wantErr != nil {
				assert.Empty(t, name)
				assert.Empty(t, checked, "an interrupted prompt must not check another name")

				return
			}
			assert.Regexp(t, `^existing-app-[a-z]+-[a-z]+-\d+$`, name)
			assert.Equal(t, "generated", cause)
			assert.Equal(t, []string{name}, checked, "check only the generated name, not the known existing app")
		})
	}
}

func TestNudgeTowardsDeployDecline(t *testing.T) {
	const helperEnv = "FLYCTL_TEST_NUDGE_DECLINE"
	if answer := os.Getenv(helperEnv); answer != "" {
		ctx, _ := interactiveNudgeContext(t, answer, "--name", "existing-app")
		// Make the prompt visible to the parent before nudgeTowardsDeploy
		// exits, so a successful child exit alone cannot satisfy the test.
		iostreams.FromContext(ctx).Out = mock.PromptOutput{Writer: os.Stdout}
		_, _, _ = determineAppName(ctx, nil, &appconfig.Config{}, "fly.toml", false)
		t.Fatal("declining must exit before name selection continues")
	}

	for _, answer := range []string{"n\r", "\r"} {
		t.Run(answer, func(t *testing.T) {
			// Declining calls os.Exit(0), so exercise it in a subprocess.
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestNudgeTowardsDeployDecline$")
			cmd.Env = append(os.Environ(), helperEnv+"="+answer)
			output, err := cmd.CombinedOutput()

			require.NoError(t, err, "child output: %s", output)
			assert.Contains(t, string(output), "fly deploy")
			assert.Contains(t, string(output), "Do you still want to launch a new app?")
			assert.Contains(t, string(output), "No")
		})
	}
}

func interactiveNudgeContext(t *testing.T, answer string, args ...string) (context.Context, *bytes.Buffer) {
	t.Helper()
	ctx := newNudgeCtx(t, args...)
	streams := iostreams.FromContext(ctx)
	// Exercise the real prompt without requiring a terminal or changing the
	// process's terminal settings.
	prompt, output, _ := mock.PromptIO(answer)
	streams.In = prompt.In
	streams.Out = prompt.Out
	streams.SetStdinTTY(true)
	streams.SetStdoutTTY(true)

	return ctx, output
}

func TestPostgresRegionSwitch(t *testing.T) {
	for _, tc := range []struct {
		name       string
		db         string
		keys       string
		wantRegion string
	}{
		{"decline", "mpg", "n\r", ""},
		{"interrupt confirmation", "mpg", "\x03", ""},
		{"interrupt selection", "managed", "y\r\x03", ""},
		{"switch", "mpg", "y\r\r", "ord"},
		{"automatic fallback", "true", "n\r", "lhr"},
		{"automatic interrupt confirmation", "true", "\x03", ""},
		{"automatic interrupt selection", "true", "y\r\x03", ""},
		{"automatic EOF confirmation", "true", "", ""},
		{"automatic EOF selection", "true", "y\r", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _, _ := newManifestEnv().launchContext(t, t.TempDir(), "--db="+tc.db, "-y")
			// Only the confirmation asks for a cursor position. The region
			// selector reads the next keystroke directly.
			ios, _, _ := mock.PromptIO(tc.keys)
			ctx = iostreams.NewContext(ctx, ios)
			lp := &plan.LaunchPlan{OrgSlug: "personal", RegionCode: "lhr"}
			pg, err := plan.DefaultPostgres(ctx, lp, true)
			if tc.wantRegion == "" {
				switch tc.keys {
				case "n\r":
					require.ErrorContains(t, err, "not available in region lhr")
				case "", "y\r":
					require.ErrorIs(t, err, io.EOF)
				default:
					require.ErrorIs(t, err, terminal.InterruptErr)
				}
				assert.Nil(t, pg.Provider())
				assert.Equal(t, "lhr", lp.RegionCode)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.wantRegion, lp.RegionCode)
			if tc.db == "true" {
				require.NotNil(t, pg.FlyPostgres)
			} else {
				require.NotNil(t, pg.ManagedPostgres)
				assert.Equal(t, tc.wantRegion, pg.ManagedPostgres.Region)
			}
		})
	}
}

func refuseCDG(ctx context.Context, refusal error) {
	client := flapsutil.ClientFromContext(ctx).(*mock.FlapsClient)
	place := client.GetPlacementsFunc
	client.GetPlacementsFunc = func(ctx context.Context, req *flaps.GetPlacementsRequest) ([]flaps.RegionPlacement, error) {
		if req.Region == "cdg" {
			return nil, refusal
		}

		return place(ctx, req)
	}
}

func TestLaunchDeprecatedRegionChoice(t *testing.T) {
	refusal := placementAPIError(t, "deprecated_region", deprecatedForPlacement+" or choose lhr explicitly")
	for _, tc := range []struct {
		name, keys string
		fromConfig bool
		wantErr    error
	}{
		{"accept flag", "y\r", false, nil},
		{"accept config", "y\r", true, nil},
		{"decline by default", "\r", true, nil},
		{"interrupt", "\x03", false, terminal.InterruptErr},
		{"input closed", "", false, io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newManifestEnv()
			dir := filepath.Join(t.TempDir(), "my-app")
			writeFiles(t, dir, dockerfileApp)
			t.Chdir(dir)
			args := []string{"--region", "cdg"}
			if tc.fromConfig {
				writeFiles(t, dir, map[string]string{"fly.toml": "app = 'my-app'\nprimary_region = 'cdg'\n"})
				env.config = loadFlyToml(t, dir)
				args = []string{"--copy-config"}
			}
			ctx, _, _ := env.launchContext(t, dir, append(args, "--no-deploy")...)
			refuseCDG(ctx, refusal)
			ios, out, _ := mock.PromptIO(tc.keys)
			ctx = iostreams.NewContext(ctx, ios)
			problems := &recoverableErrorBuilder{canEnterUi: launchUiAvailable(ctx)}
			m, cache, err := buildManifest(ctx, nil, problems)
			require.ErrorIs(t, err, tc.wantErr)
			assert.Empty(t, env.created)
			assert.Contains(t, out.String(), "cdg")
			assert.Contains(t, out.String(), "Launch in lhr instead?")
			if tc.wantErr != nil {
				return
			}
			if tc.keys == "\r" {
				require.Len(t, problems.errors, 1)
				assert.Equal(t, "cdg", m.Plan.RegionCode)
				assert.Equal(t, "cdg", loadFlyToml(t, dir).PrimaryRegion)

				return
			}
			require.Empty(t, problems.errors)
			require.Equal(t, "lhr", m.Plan.RegionCode)
			_, err = launchPlan(t, manifestResult{ctx: ctx, manifest: m, cache: cache})
			require.NoError(t, err)
			require.Len(t, env.created, 1)
			assert.Equal(t, "lhr", loadFlyToml(t, dir).PrimaryRegion)
		})
	}
}

// Keep the original problems for the Launch UI, including when the streams
// look interactive but can't be used to ask a question.
func TestLaunchDeprecatedRegionIncompletePlan(t *testing.T) {
	for _, name := range []string{"my-app", "InvalidName"} {
		t.Run(name, func(t *testing.T) {
			env := newManifestEnv()
			dir := filepath.Join(t.TempDir(), "my-app")
			writeFiles(t, dir, dockerfileApp)
			t.Chdir(dir)
			ctx, _, _ := env.launchContext(t, dir, "--name", name, "--region", "cdg")
			refuseCDG(ctx, placementRefusal(400, deprecatedCDG))
			ios := iostreams.FromContext(ctx)
			ios.SetStdinTTY(true)
			ios.SetStdoutTTY(true)
			if name == "InvalidName" {
				// This answer belongs to the UI prompt.
				ios, _, _ = mock.PromptIO("y\r")
				ctx = iostreams.NewContext(ctx, ios)
			}
			problems := &recoverableErrorBuilder{canEnterUi: launchUiAvailable(ctx)}
			m, _, err := buildManifest(ctx, nil, problems)
			require.NoError(t, err)
			assert.Equal(t, "cdg", m.Plan.RegionCode)
			assert.Contains(t, problems.summary(), deprecatedCDG)
			if name == "InvalidName" {
				require.Len(t, problems.errors, 2)
				assert.Equal(t, "app_name", problems.errors[0].field)
				assert.Empty(t, env.placements, "don't suggest a region for an incomplete plan")
			}
		})
	}
}

// The first deploy honors --primary-region even after launch writes fly.toml.
func TestDeprecatedRegionDeployOverride(t *testing.T) {
	for _, primary := range []string{"cdg", "fra", " LHR "} {
		t.Run(primary, func(t *testing.T) {
			env := newManifestEnv()
			ctx, _, _ := env.launchContext(t, t.TempDir(), "--region", "cdg", "--primary-region", primary)
			refuseCDG(ctx, placementRefusal(400, deprecatedCDG))
			ios, out, _ := mock.PromptIO("y\r")
			ctx = iostreams.NewContext(ctx, ios)
			region, _, err := determineRegion(ctx, appconfig.NewConfig(), &env.org, nil, true)
			if primary == " LHR " {
				require.NoError(t, err)
				assert.Equal(t, "lhr", region)

				return
			}
			require.ErrorContains(t, err, "Region cdg is deprecated")
			assert.Equal(t, "cdg", region)
			assert.Contains(t, flyerr.GetErrorSuggestion(err), "remove --primary-region and rerun with --region lhr")
			assert.NotContains(t, out.String(), "instead?")
		})
	}
}
