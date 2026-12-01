package tokens

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestListJSON(t *testing.T) {
	expires := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	revoked := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	fs := pflag.NewFlagSet("list", pflag.ContinueOnError)
	fs.String("scope", "", "")
	fs.String("app", "", "")
	fs.String("config", "", "")
	fs.String("org", "", "")
	require.NoError(t, fs.Parse([]string{"--app", "my-app"}))

	ios, _, out, _ := iostreams.Test()
	ctx := iostreams.NewContext(flag.NewContext(t.Context(), fs), ios)
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: true})
	ctx = appconfig.WithName(ctx, "my-app")
	ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
		GetAppLimitedAccessTokensFunc: func(_ context.Context, appName string) ([]fly.LimitedAccessToken, error) {
			require.Equal(t, "my-app", appName)
			return []fly.LimitedAccessToken{
				{Id: "tok1", Name: "deploy", Token: "secret", ExpiresAt: expires, User: fly.User{Email: "a@example.com"}},
				{Id: "tok2", Name: "old", Token: "secret", ExpiresAt: expires, RevokedAt: &revoked, User: fly.User{Email: "b@example.com"}},
			}, nil
		},
	})

	require.NoError(t, runList(ctx))
	require.NotContains(t, out.String(), "secret")
	require.NotContains(t, out.String(), "Tokens for app")

	var got []map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))
	require.JSONEq(t, `[
		{"id":"tok1","name":"deploy","created_by":"a@example.com","expires_at":"2027-01-02T03:04:05Z","revoked_at":null},
		{"id":"tok2","name":"old","created_by":"b@example.com","expires_at":"2027-01-02T03:04:05Z","revoked_at":"2026-06-01T00:00:00Z"}
	]`, out.String())
}
