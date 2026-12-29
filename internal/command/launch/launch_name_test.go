package launch

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command/launch/plan"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

func TestAppNameIsDerived(t *testing.T) {
	assert.True(t, appNameIsDerived(&launchPlanSource{appNameSource: appNameDerivedFromDir}))
	assert.False(t, appNameIsDerived(&launchPlanSource{appNameSource: "specified on the command line"}))
	assert.False(t, appNameIsDerived(&launchPlanSource{appNameSource: "from your fly.toml"}))
	assert.False(t, appNameIsDerived(nil))
}

func flapsError(status int, body string) error {
	return &flaps.FlapsError{
		OriginalError:      errors.New(body),
		ResponseStatusCode: status,
		ResponseBody:       []byte(body),
	}
}

func TestLaunchDoesNotReplayCreate(t *testing.T) {
	for _, tc := range []struct {
		args   []string
		status int
	}{
		{[]string{"--name", "chosen"}, http.StatusBadGateway},
		{[]string{"--generate-name"}, http.StatusServiceUnavailable},
		{[]string{"--name", "chosen", "--force-name"}, http.StatusServiceUnavailable},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			res, err := newManifestEnv().buildManifestFrom(t, "my-app", dockerfileApp, append(tc.args, "--no-deploy")...)
			require.NoError(t, err)

			// The app was created, but the gateway lost the response.
			// A second POST would report our own app as a name conflict.
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				if posts.Add(1) == 1 {
					http.Error(w, "lost response", tc.status)
					return
				}
				http.Error(w, `{"status":"name_taken"}`, http.StatusUnprocessableEntity)
			}))
			t.Cleanup(server.Close)
			t.Setenv("FLY_FLAPS_BASE_URL", server.URL)
			client, err := flaps.NewWithOptions(res.ctx, flaps.NewClientOpts{})
			require.NoError(t, err)
			flapsutil.ClientFromContext(res.ctx).(*mock.FlapsClient).CreateAppFunc = client.CreateApp

			_, err = launchPlan(t, res)
			assert.Equal(t, int32(1), posts.Load())
			assert.ErrorIs(t, err, flapsError(tc.status, "lost response"))
			assert.NoFileExists(t, filepath.Join(res.dir, "fly.toml"))
		})
	}
}

// createApp picks a free name only when the API says the name is taken, going
// by its status code rather than the message: a retry that gave up can carry
// the "taken" text from an attempt that may have created the app, and the race
// with another create returns name_taken with a generic message.
func TestCreateAppRenamesOnlyWhenTheNameIsTaken(t *testing.T) {
	for _, tc := range []struct {
		name       string
		createErr  error
		nameSource string
		wantRename bool
		recheckErr error
		wantErr    error
	}{
		{
			name:       "name_taken status",
			recheckErr: flapsError(http.StatusForbidden, "unauthorized"),
			createErr:  flapsError(http.StatusUnprocessableEntity, `{"error":"uniqueness constraint violated","status":"name_taken"}`),
			nameSource: appNameDerivedFromDir,
			wantRename: true,
		},
		{
			name:       "legacy message without a status",
			recheckErr: flapsError(http.StatusUnauthorized, "unauthorized"),
			createErr:  flapsError(http.StatusUnprocessableEntity, `{"error":"Validation failed: Name has already been taken"}`),
			nameSource: appNameDerivedFromDir,
			wantRename: true,
		},
		{
			name:       "still missing after the replication wait",
			createErr:  flapsError(http.StatusUnprocessableEntity, `{"status":"name_taken"}`),
			nameSource: appNameDerivedFromDir,
			recheckErr: flaps.ErrFlapsNotFound,
		},
		{
			name:       "recent app is now visible",
			createErr:  flapsError(http.StatusUnprocessableEntity, `{"status":"name_taken"}`),
			nameSource: appNameDerivedFromDir,
			wantErr:    prompt.ErrNonInteractive,
		},
		{
			name:       "failed recheck cannot justify a second app",
			createErr:  flapsError(http.StatusUnprocessableEntity, `{"status":"name_taken"}`),
			nameSource: appNameDerivedFromDir,
			recheckErr: context.DeadlineExceeded,
			wantErr:    context.DeadlineExceeded,
		},
		{
			name:       "other failure carrying the taken message",
			createErr:  flapsError(http.StatusServiceUnavailable, `{"error":"retry gave up after: Validation failed: Name has already been taken","status":"insufficient_capacity"}`),
			nameSource: appNameDerivedFromDir,
		},
		{
			name:       "name the user chose",
			createErr:  flapsError(http.StatusUnprocessableEntity, `{"error":"uniqueness constraint violated","status":"name_taken"}`),
			nameSource: "specified on the command line",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var created []string
			ios, _, _, _ := iostreams.Test()
			ctx := iostreams.NewContext(context.Background(), ios)
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{})
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				GetAppFunc: func(_ context.Context, name string) (*flaps.App, error) {
					assert.Equal(t, "my-app", name)
					if tc.recheckErr != nil {
						return nil, tc.recheckErr
					}
					return &flaps.App{Name: name}, nil
				},
				CreateAppFunc: func(_ context.Context, req flaps.CreateAppRequest) (*flaps.App, error) {
					created = append(created, req.Name)
					if len(created) == 1 {
						return nil, tc.createErr
					}
					return &flaps.App{Name: req.Name}, nil
				},
				AppNameAvailableFunc: func(context.Context, string) (bool, error) { return true, nil },
				WaitForAppFunc:       func(context.Context, string) error { return nil },
			})

			state := &launchState{
				LaunchManifest: LaunchManifest{
					Plan:       &plan.LaunchPlan{AppName: "my-app", OrgSlug: "personal"},
					PlanSource: &launchPlanSource{appNameSource: tc.nameSource},
				},
				planBuildCache: planBuildCache{appConfig: appconfig.NewConfig(), tentativeAppName: true},
				cache:          map[string]any{},
			}

			app, err := state.createApp(ctx)

			if !tc.wantRename {
				if tc.wantErr == nil {
					tc.wantErr = tc.createErr
				}
				assert.ErrorIs(t, err, tc.wantErr)
				assert.Equal(t, []string{"my-app"}, created)
				assert.Equal(t, "my-app", state.Plan.AppName)

				return
			}
			require.NoError(t, err)
			require.Len(t, created, 2)
			assert.Regexp(t, `^my-app-[a-z]+-[a-z]+-\d+$`, created[1])
			assert.Equal(t, created[1], app.Name)
			assert.Equal(t, created[1], state.Plan.AppName)
			assert.Equal(t, created[1], state.appConfig.AppName)
		})
	}
}
