package machine

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/mock"
)

// Flaps answers "machine not found" for a machine in an app that doesn't
// exist, too. The error should then blame the app, not the machine.
func TestRewriteMachineNotFoundErrors(t *testing.T) {
	machineNotFound := errors.New("failed to get VM 1234abcd: machine not found")

	for _, tc := range []struct {
		name           string
		err            error
		getApp         func(context.Context, string) (*flaps.App, error)
		want           string
		wantSuggestion string
	}{
		{
			name: "app exists",
			err:  machineNotFound,
			getApp: func(context.Context, string) (*flaps.App, error) {
				return &flaps.App{Name: "my-app"}, nil
			},
			want: "machine 1234abcd was not found in app 'my-app'",
		},
		{
			name: "app missing",
			err:  machineNotFound,
			getApp: func(context.Context, string) (*flaps.App, error) {
				return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusNotFound, OriginalError: errors.New("app not found")}
			},
			want:           "app 'my-app' was not found",
			wantSuggestion: "Check the app name (from --app or fly.toml) against `fly apps list`.",
		},
		{
			name: "app lookup fails",
			err:  machineNotFound,
			getApp: func(context.Context, string) (*flaps.App, error) {
				return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusInternalServerError, OriginalError: errors.New("boom")}
			},
			want: "machine 1234abcd was not found in app 'my-app'",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := appconfig.WithName(t.Context(), "my-app")
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{GetAppFunc: tc.getApp})

			err := rewriteMachineNotFoundErrors(ctx, tc.err, "1234abcd")
			require.EqualError(t, err, tc.want)
			require.Equal(t, tc.wantSuggestion, flyerr.GetErrorSuggestion(err))
		})
	}

	t.Run("other errors are left alone", func(t *testing.T) {
		ctx := flapsutil.NewContextWithClient(t.Context(), &mock.FlapsClient{})
		require.NoError(t, rewriteMachineNotFoundErrors(ctx, errors.New("connection refused"), "1234abcd"))
	})
}
