package ssh

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/agent/agenttest"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

type lookupTransport func(*http.Request) (*http.Response, error)

func (f lookupTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestConsoleOrganizationHandshakeTimeout(t *testing.T) {
	t.Setenv("FLY_FLAPS_BASE_URL", "")
	t.Setenv("FLY_UIEX_BASE_URL", "")
	for _, tc := range []struct {
		name       string
		recoverOrg bool
	}{
		{"app recovers but organization times out", false},
		{"both recover", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.recoverOrg {
				agenttest.Start(t, "establish owner ", "reached tunnel probe")
			}
			// Stall TLS below both clients' retry policies.
			stall := &http.Transport{
				TLSHandshakeTimeout: 10 * time.Millisecond,
				DialContext: func(context.Context, string, string) (net.Conn, error) {
					client, server := net.Pipe()
					t.Cleanup(func() { server.Close() })

					return client, nil
				},
			}
			var apps, orgs int
			transport := lookupTransport(func(r *http.Request) (*http.Response, error) {
				require.Equal(t, http.MethodGet, r.Method)
				var body string
				switch r.URL.String() {
				case "https://api.machines.dev/v1/apps/example":
					apps++
					if apps == 1 {
						return stall.RoundTrip(r)
					}
					body = `{"name":"example","organization":{"slug":"owner"}}`
				case "https://api.fly.io/api/v1/organizations/owner":
					orgs++
					if orgs == 1 || !tc.recoverOrg {
						return stall.RoundTrip(r)
					}
					body = `{"organization":{"slug":"owner"}}`
				default:
					t.Fatalf("unexpected request %s", r.URL)
				}

				return &http.Response{Request: r, StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			ios, _, stdout, stderr := iostreams.Test()
			ctx := iostreams.NewContext(t.Context(), ios)
			ctx = flag.NewContext(appconfig.WithName(ctx, "example"), newConsole().Flags())
			token := tokens.Parse("test-token")
			ctx = config.NewContext(ctx, &config.Config{Tokens: token})
			ctx = flyutil.NewContextWithClient(ctx, &mock.Client{})
			machines, err := flapsutil.NewClientWithOptions(ctx, flaps.NewClientOpts{Tokens: token, Transport: transport})
			require.NoError(t, err)
			ctx = flapsutil.NewContextWithClient(ctx, machines)
			client, err := uiex.NewWithOptions(ctx, uiex.NewClientOpts{Tokens: token, Transport: transport})
			require.NoError(t, err)
			err = runConsole(uiexutil.NewContextWithClient(ctx, client))
			require.Equal(t, 2, apps)
			require.NotContains(t, stdout.String()+stderr.String(), "TLS setup timed out")
			hint := flyerr.GetErrorSuggestion(err)
			if tc.recoverOrg {
				require.ErrorContains(t, err, "reached tunnel probe")
				require.Equal(t, 2, orgs)
				require.Empty(t, hint)
				return
			}
			require.ErrorContains(t, err, "net/http: TLS handshake timeout")
			require.Equal(t, 4, orgs)
			require.Contains(t, hint, "TLS setup timed out during the organization lookup")
			require.Contains(t, hint, "HTTPS connectivity to api.fly.io")
			require.Contains(t, hint, "HTTPS proxy")
			require.NotContains(t, hint, "api.machines.dev")
		})
	}
}
