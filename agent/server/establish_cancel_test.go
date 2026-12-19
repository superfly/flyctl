package server

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/agent/internal/proto"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/internal/wireguard"
	"github.com/superfly/flyctl/wg"
)

func TestCanceledReestablishKeepsTunnel(t *testing.T) {
	for _, phase := range []string{"viewer", "registration", "gateway error", "save retry"} {
		t.Run(phase, func(t *testing.T) {
			ctx, srv := newPersonalServer(t)
			t.Setenv("FLY_AGENT_WG_REGION", "iad")
			commandCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			if phase == "save retry" {
				// A file cannot be a directory. Fail only the first save.
				commandCtx = state.WithConfigDirectory(commandCtx, srv.ConfigFile)
			}
			pub, priv := wireguard.C25519pair()
			gateway, _ := wireguard.C25519pair()
			old, err := wg.Connect(ctx, &wg.WireGuardState{Org: "team", LocalPublic: pub, LocalPrivate: priv,
				Peer: fly.CreatedWireGuardPeer{Peerip: "fdaa:0:1::2", Endpointip: "127.0.0.1", Pubkey: gateway}})
			require.NoError(t, err)
			tk := tunnelKey{orgSlug: "team"}
			srv.tunnels[tk] = old

			c, conn := net.Pipe()
			defer c.Close()
			require.NoError(t, c.SetDeadline(time.Now().Add(5*time.Second)))
			var viewers, creates atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.Contains(string(body), "organization(slug:"):
					io.WriteString(w, `{"data":{"organization":{"id":"org-id","slug":"team"}}}`)
				case strings.Contains(string(body), "viewer"):
					viewers.Add(1)
					if phase == "viewer" {
						c.Close()
						select {
						case <-r.Context().Done():
							return
						case <-time.After(2 * time.Second):
							t.Error("viewer lookup still active after disconnect")
						}
					}
					io.WriteString(w, `{"data":{"viewer":{"email":"test@example.org"}}}`)
				case strings.Contains(string(body), "addWireGuardPeer"):
					creates.Add(1)
					// Cancel synchronously while the one-time key is in flight.
					cancel()
					if phase == "gateway error" {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					fmt.Fprintf(w, `{"data":{"addWireGuardPeer":{"peerip":"fdaa:0:1::3","endpointip":"127.0.0.1","pubkey":%q,"presharedKey":%q}}}`, gateway, gateway)
				default:
					t.Error("unexpected query")
				}
			}))
			defer api.Close()
			fly.SetBaseURL(api.URL)
			defer fly.SetBaseURL("")
			done := make(chan struct{})
			go func() { defer close(done); runSession(commandCtx, srv, conn, 1) }()
			require.NoError(t, proto.Write(c, "reestablish", "team", ""))
			// The command can send its error before runSession closes the pipe.
			frame, err := proto.Read(c)
			switch err {
			case nil:
				require.True(t, strings.HasPrefix(string(frame), "err "), "expected an error reply")
			case io.EOF, io.ErrUnexpectedEOF, io.ErrClosedPipe:
				// The pipe closed before or during the reply.
			default:
				t.Fatal(err)
			}
			<-done
			require.Equal(t, int32(1), viewers.Load())
			require.Same(t, old, srv.tunnels[tk], "replaced the existing tunnel")
			select {
			case <-old.Done():
				t.Fatal("closed the existing tunnel")
			default:
			}
			if phase == "save retry" {
				validator := &mock.Client{ValidateWireGuardPeersFunc: func(_ context.Context, ips []string) ([]string, error) {
					require.Equal(t, []string{"fdaa:0:1::3"}, ips)

					return nil, nil
				}}
				require.NoError(t, wireguard.PruneInvalidPeers(ctx, validator))
			}
			reply := personalCommand(t, ctx, srv, "", "establish", "team", "")
			require.True(t, strings.HasPrefix(reply, "ok "))
			if phase == "viewer" {
				require.Zero(t, creates.Load())
			} else {
				require.Equal(t, int32(1), creates.Load())
			}
			if phase == "viewer" || phase == "gateway error" {
				require.Same(t, old, srv.tunnels[tk])
				return
			}
			// An automatic reestablish can mean the old peer was rejected.
			// The next live command must pick up the newly saved peer.
			require.NotSame(t, old, srv.tunnels[tk])
			current, _ := srv.tunnels[tk].StateAndConfig()
			require.Equal(t, "fdaa:0:1::3", current.Peer.Peerip)
			require.Equal(t, int32(1), viewers.Load())
			saved, err := wireguard.GetWireGuardState()
			require.NoError(t, err)
			require.NotNil(t, saved["team"])
			require.Equal(t, gateway, saved["team"].PresharedKey)
		})
	}
}
