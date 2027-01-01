package apps

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Khan/genqlient/graphql"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/internal/appsecrets"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

func TestRunDestroySafeguards(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"missing apps", nil, "no app names provided"},
		{"headless requires confirmation", []string{"production"}, "yes flag must be specified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newDestroy()
			require.NoError(t, cmd.ParseFlags(tc.args))
			ios, _, out, _ := iostreams.Test()
			ctx := iostreams.NewContext(flag.NewContext(t.Context(), cmd.Flags()), ios)
			calls := 0
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				DeleteAppFunc: func(context.Context, string) error { calls++; return nil },
			})
			require.ErrorContains(t, RunDestroy(ctx), tc.want)
			require.Zero(t, calls)
			require.Empty(t, out.String())
		})
	}
}

func TestRunDestroyBatch(t *testing.T) {
	denied := errors.New("delete denied")
	for _, tc := range []struct {
		name, failAt string
	}{
		{"success", ""}, {"failure stops the batch", "two"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			t.Setenv("FLY_CONFIG_DIR", dir)
			old := viper.Get(flyctl.ConfigAppSecretsMinvers)
			t.Cleanup(func() { viper.Set(flyctl.ConfigAppSecretsMinvers, old) })
			viper.Set(flyctl.ConfigAppSecretsMinvers, map[string]uint64{"one": 1, "two": 2, "three": 3, "unrelated": 4})
			cmd := newDestroy()
			require.NoError(t, cmd.ParseFlags([]string{"--yes", "one", "two", "three"}))
			ios, _, out, _ := iostreams.Test()
			ctx := iostreams.NewContext(flag.NewContext(t.Context(), cmd.Flags()), ios)
			ctx = state.WithConfigDirectory(ctx, dir)
			var deleted []string
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				GetAppFunc: func(_ context.Context, name string) (*flaps.App, error) {
					return &flaps.App{Name: name, Organization: flaps.AppOrganizationInfo{Slug: "owner"}}, nil
				},
				DeleteAppFunc: func(_ context.Context, name string) error {
					deleted = append(deleted, name)
					if name == tc.failAt {
						return denied
					}
					return nil
				},
			})
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
				GetOrganizationFunc: func(_ context.Context, slug string) (*uiex.Organization, error) {
					require.Equal(t, "owner", slug)
					return &uiex.Organization{Slug: slug}, nil
				},
			})
			ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
				GenqClientFunc: func() graphql.Client {
					return mock.GraphQLClient(func(_ context.Context, req *graphql.Request, resp *graphql.Response) error {
						require.Equal(t, "ListOrganizationAddOns", req.OpName)
						return json.Unmarshal([]byte(`{"organization":{"addOns":{"nodes":[]}}}`), resp.Data)
					})
				},
			})
			err := RunDestroy(ctx)
			if tc.failAt == "" {
				require.NoError(t, err)
				require.Equal(t, []string{"one", "two", "three"}, deleted)
				require.Equal(t, "Destroyed app one\nDestroyed app two\nDestroyed app three\n", out.String())
			} else {
				require.ErrorIs(t, err, denied)
				require.Equal(t, []string{"one", "two"}, deleted)
				require.Equal(t, "Destroyed app one\n", out.String())
				version, err := appsecrets.GetMinvers("two")
				require.NoError(t, err)
				require.NotNil(t, version)
				require.Equal(t, uint64(2), *version)
			}
			version, err := appsecrets.GetMinvers("one")
			require.NoError(t, err)
			require.Nil(t, version)
			version, err = appsecrets.GetMinvers("unrelated")
			require.NoError(t, err)
			require.NotNil(t, version)
			require.Equal(t, uint64(4), *version)
		})
	}
}

// Ensure a failed lookup names the app, stops the batch, and tells a missing
// app apart from an API failure or an interrupted command.
func TestRunDestroyAppLookupFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		code     tracing.WorkflowErrorCode
		wantCode string
	}{
		{"not found", &flaps.FlapsError{ResponseStatusCode: http.StatusNotFound, OriginalError: errors.New("app not found")}, tracing.WorkflowErrorAppNotFound, "app_not_found"},
		{"server error", &flaps.FlapsError{ResponseStatusCode: http.StatusInternalServerError, OriginalError: errors.New("internal server error")}, tracing.WorkflowErrorAppLookup, "app_lookup_failed"},
		{"canceled", context.Canceled, tracing.WorkflowErrorCanceled, "canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newDestroy()
			require.NoError(t, cmd.ParseFlags([]string{"--yes", "one", "two"}))
			ios, _, out, _ := iostreams.Test()
			ctx := iostreams.NewContext(flag.NewContext(t.Context(), cmd.Flags()), ios)
			var lookups []string
			deletes := 0
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				GetAppFunc: func(_ context.Context, name string) (*flaps.App, error) {
					lookups = append(lookups, name)
					return nil, tc.err
				},
				DeleteAppFunc: func(context.Context, string) error { deletes++; return nil },
			})

			err := RunDestroy(ctx)
			require.ErrorIs(t, err, tc.err)
			require.EqualError(t, err, "looking up app one: "+tc.err.Error())
			code := tracing.WorkflowErrorCodeFor(err)
			require.Equal(t, tc.code, code)
			require.Equal(t, tc.wantCode, code.String())
			require.Equal(t, []string{"one"}, lookups)
			require.Zero(t, deletes)
			require.Empty(t, out.String())
		})
	}
}

type appDeleteTransport func(*http.Request) (*http.Response, error)

func (f appDeleteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func testDestroyFailure(t *testing.T, roundTrip appDeleteTransport) error {
	t.Helper()
	var result error
	synctest.Test(t, func(t *testing.T) {
		cmd := newDestroy()
		require.NoError(t, cmd.ParseFlags([]string{"--yes", "fixture", "second"}))
		ios, _, out, _ := iostreams.Test()
		ctx := iostreams.NewContext(flag.NewContext(t.Context(), cmd.Flags()), ios)
		var attempts []string
		client, err := flapsutil.NewClientWithOptions(ctx, flaps.NewClientOpts{
			Tokens: tokens.Parse("test-token"),
			Transport: appDeleteTransport(func(req *http.Request) (*http.Response, error) {
				require.Equal(t, http.MethodDelete, req.Method)
				attempts = append(attempts, req.URL.Path)
				deadline, ok := req.Context().Deadline()
				require.True(t, ok, "the delete request needs a deadline")
				require.Equal(t, 2*time.Minute, time.Until(deadline))

				return roundTrip(req)
			}),
		})
		require.NoError(t, err)
		ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
			GetAppFunc: func(_ context.Context, name string) (*flaps.App, error) {
				return &flaps.App{Name: name, Organization: flaps.AppOrganizationInfo{Slug: "owner"}}, nil
			},
			DeleteAppFunc: client.DeleteApp,
		})
		ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
			GetOrganizationFunc: func(_ context.Context, slug string) (*uiex.Organization, error) {
				return &uiex.Organization{Slug: slug}, nil
			},
		})
		ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
			GenqClientFunc: func() graphql.Client {
				return mock.GraphQLClient(func(_ context.Context, req *graphql.Request, resp *graphql.Response) error {
					return json.Unmarshal([]byte(`{"organization":{"addOns":{"nodes":[]}}}`), resp.Data)
				})
			},
		})

		result = RunDestroy(ctx)
		require.Error(t, result)
		require.Equal(t, []string{"/v1/apps/fixture"}, attempts)
		require.Empty(t, out.String())
	})

	return result
}

func TestRunDestroyReportsUnconfirmedDeletion(t *testing.T) {
	err := testDestroyFailure(t, func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()

		return nil, req.Context().Err()
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "waiting for the Machines API to confirm deletion of app fixture")
}

func TestRunDestroyRefused(t *testing.T) {
	const quota = `{"error":"app deletions limited to 100/minute"}`
	for _, tc := range []struct {
		name        string
		status      int
		body, delay string
		hint        bool
	}{
		{"shared limit", 429, quota, "17", true},
		{"no reset", 429, quota, "", false},
		{"invalid reset", 429, quota, "1.5", false},
		{"zero", 429, quota, "0", false},
		{"other limit", 429, `{"error":"another limit"}`, "17", false},
		{"validation", 422, quota, "17", false},
		{"unavailable", 503, quota, "17", false},
		{"redirect", 307, "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := testDestroyFailure(t, func(req *http.Request) (*http.Response, error) {
				h := make(http.Header)
				if tc.delay != "" {
					h.Set("Retry-After", tc.delay)
				}
				if tc.status == 307 {
					h.Set("Location", req.URL.Path)
				}

				return &http.Response{StatusCode: tc.status, Header: h, Body: io.NopCloser(strings.NewReader(tc.body)), Request: req}, nil
			})
			if tc.status == 307 {
				require.ErrorContains(t, err, "refusing to redirect")
				return
			}
			var apiErr *flaps.FlapsError
			require.ErrorAs(t, err, &apiErr)
			require.Equal(t, tc.status, apiErr.ResponseStatusCode)
			require.Equal(t, tc.body, apiErr.ResponseBodyString())
			if tc.hint {
				require.Contains(t, flyerr.GetErrorSuggestion(err), "17s")
				require.Contains(t, flyerr.GetErrorSuggestion(err), "organization")
				require.Contains(t, flyerr.GetErrorSuggestion(err), "fixture")
			} else {
				require.Empty(t, flyerr.GetErrorSuggestion(err))
			}
		})
	}
}
