package agent

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/tokens"

	"github.com/superfly/flyctl/agent/internal/proto"
	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/wg"
)

func remoteAgentMock(t *testing.T, wantEstablish, probeReply string) {
	t.Helper()

	if !bindsUnixSocket() {
		t.Skip("unix sockets not supported on this host")
	}

	sockDir, err := os.MkdirTemp("", "fly-agent-test-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	sockPath := filepath.Join(sockDir, "agent.sock")
	listener, err := net.Listen("unix", sockPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	t.Setenv(SocketPathEnvKey, sockPath)
	t.Setenv(TokenModeEnvKey, "1")

	pingPayload, err := json.Marshal(PingResponse{
		PID:       1,
		Version:   buildinfo.Version().String(),
		TokenMode: true,
	})
	require.NoError(t, err)

	estPayload, err := json.Marshal(EstablishResponse{
		WireGuardState: &wg.WireGuardState{Org: "acme"},
		TunnelConfig:   &wg.Config{},
	})
	require.NoError(t, err)

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			data, err := proto.Read(conn)
			if err == nil {
				msg := string(data)
				switch {
				case msg == "ping":
					_ = proto.Write(conn, "ok", string(pingPayload))
				case strings.HasPrefix(msg, "establish "):
					if msg != wantEstablish {
						t.Errorf("got %q, want %q", msg, wantEstablish)
					}
					_ = proto.Write(conn, "ok", string(estPayload))
				case strings.HasPrefix(msg, "probe "):
					if probeReply == "" {
						_ = proto.Write(conn, "ok")
					} else {
						_ = proto.Write(conn, "err", probeReply)
					}
				default:
					_ = proto.Write(conn, "err", "unexpected command: "+msg)
				}
			}
			_ = conn.Close()
		}
	}()
}

func testBringUpApp() *fly.AppCompact {
	return &fly.AppCompact{
		Name: "acme-app",
		Organization: &fly.OrganizationBasic{
			Slug: "acme",
		},
	}
}

func testBringUpContext(t *testing.T, ios *iostreams.IOStreams) context.Context {
	t.Helper()

	ctx := iostreams.NewContext(t.Context(), ios)

	return config.NewContext(ctx, &config.Config{Tokens: new(tokens.Tokens)})
}

func TestBringUpAgentStopsProgressIndicatorOnTunnelError(t *testing.T) {
	remoteAgentMock(t, "establish acme ", `Error contacting Fly.io API when probing "acme": network is unreachable`)

	ios, _, _, _ := iostreams.Test()
	ios.SetProgressIndicatorEnabled(true)

	ctx, cancel := context.WithTimeout(testBringUpContext(t, ios), 2*time.Second)
	defer cancel()

	_, _, err := BringUpAgent(ctx, nil, testBringUpApp(), "", false)
	require.ErrorContains(t, err, "tunnel unavailable")
	require.False(t, ios.HasProgressIndicator(), "progress indicator should stop when WaitForTunnel fails")
}

func TestBringUpAgentStopsProgressIndicatorOnSuccess(t *testing.T) {
	remoteAgentMock(t, "establish acme ", "")

	ios, _, _, _ := iostreams.Test()
	ios.SetProgressIndicatorEnabled(true)

	ctx, cancel := context.WithTimeout(testBringUpContext(t, ios), 2*time.Second)
	defer cancel()

	client, dialer, err := BringUpAgent(ctx, nil, testBringUpApp(), "", false)
	require.NoError(t, err)
	require.NotNil(t, client)
	require.NotNil(t, dialer)
	require.False(t, ios.HasProgressIndicator(), "progress indicator should stop when WaitForTunnel succeeds")
}

func TestBringUpAgentQuietSkipsProgressIndicator(t *testing.T) {
	remoteAgentMock(t, "establish acme ", `Error contacting Fly.io API when probing "acme": network is unreachable`)

	ios, _, _, _ := iostreams.Test()
	ios.SetProgressIndicatorEnabled(true)

	ctx, cancel := context.WithTimeout(testBringUpContext(t, ios), 2*time.Second)
	defer cancel()

	_, _, err := BringUpAgent(ctx, nil, testBringUpApp(), "", true)
	require.ErrorContains(t, err, "tunnel unavailable")
	require.False(t, ios.HasProgressIndicator())
}

func TestBringUpAgentOrganization(t *testing.T) {
	for _, tc := range []struct {
		name, slug, network, wantRequest string
		resolved                         bool
		wantLookups                      int
	}{
		{"resolved", "demo", "default", "establish renamed ", true, 0},
		{"personal alias", "personal", "blue", "establish personal blue", true, 0},
		{"slug only", "demo", "blue", "establish renamed blue", false, 1},
		{"alias only", "personal", "default", "establish personal ", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remoteAgentMock(t, tc.wantRequest, "")
			ios, _, _, _ := iostreams.Test()
			ctx, cancel := context.WithTimeout(testBringUpContext(t, ios), 2*time.Second)
			defer cancel()
			org := &uiex.Organization{Slug: "renamed"}
			lookups := 0
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
				GetOrganizationFunc: func(_ context.Context, slug string) (*uiex.Organization, error) {
					lookups++
					require.Equal(t, tc.slug, slug)

					return org, nil
				},
			})

			var err error
			if tc.resolved {
				_, _, err = BringUpAgentForOrg(ctx, nil, tc.slug, org, tc.network, true)
			} else {
				_, _, err = BringUpAgentOrgSlug(ctx, nil, tc.slug, tc.network, true)
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantLookups, lookups)
		})
	}
}
