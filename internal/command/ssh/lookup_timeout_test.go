package ssh

import (
	"context"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
)

func TestConsoleOrganizationHandshakeTimeout(t *testing.T) {
	t.Setenv("FLY_UIEX_BASE_URL", "https://api.fly.io")
	synctest.Test(t, func(t *testing.T) {
		flags := pflag.NewFlagSet("ssh", pflag.ContinueOnError)
		flags.Bool("quiet", true, "")
		ctx := flag.NewContext(appconfig.WithName(t.Context(), "example"), flags)
		ctx = config.NewContext(ctx, &config.Config{Tokens: tokens.Parse("test-token")})
		ctx = flyutil.NewContextWithClient(ctx, &mock.Client{})
		ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{GetAppFunc: func(context.Context, string) (*flaps.App, error) {
			return &flaps.App{Name: "example", Organization: flaps.AppOrganizationInfo{Slug: "org"}}, nil
		}})

		// Let net/http produce its own handshake timeout on every attempt.
		var attempts int
		transport := &http.Transport{
			TLSHandshakeTimeout: time.Second,
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				attempts++
				client, server := net.Pipe()
				t.Cleanup(func() { server.Close() })

				return client, nil
			},
		}
		client, err := uiex.NewWithOptions(ctx, uiex.NewClientOpts{Transport: transport})
		require.NoError(t, err)
		err = runConsole(uiexutil.NewContextWithClient(ctx, client))
		require.ErrorContains(t, err, "net/http: TLS handshake timeout")
		require.Equal(t, 4, attempts)
		hint := flyerr.GetErrorSuggestion(err)
		require.Contains(t, hint, "TLS setup timed out during the organization lookup")
		require.Contains(t, hint, "HTTPS connectivity to api.fly.io")
		require.Contains(t, hint, "HTTPS proxy")
	})
}
