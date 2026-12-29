package server

import (
	"io"
	"log"
	"net"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/agent/internal/proto"
	"github.com/superfly/flyctl/wg"
)

func TestProbeClientDisconnect(t *testing.T) {
	for _, verb := range []string{"probe", "probe-diagnostics"} {
		t.Run(verb, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, conn := net.Pipe()
				defer client.Close()
				defer conn.Close()

				// Pause probeTunnel at its first log write, after dispatch but
				// before the failed lookup can trigger recovery work.
				reader, writer := io.Pipe()
				defer writer.Close()
				srv := &server{
					Options:          Options{Logger: log.New(writer, "", 0)},
					tunnels:          map[tunnelKey]*wg.Tunnel{{orgSlug: "acme"}: heldTunnel("test", "fdaa::a")},
					validatePeersNow: make(chan struct{}, 1),
				}
				s := &session{srv: srv, conn: conn, logger: log.New(io.Discard, "", 0)}
				done := make(chan struct{})
				go func() {
					defer close(done)
					s.runCommand(t.Context())
				}()
				require.NoError(t, proto.Write(client, verb, "acme", ""))
				synctest.Wait()
				require.NoError(t, client.Close())
				synctest.Wait()
				require.NoError(t, reader.Close())
				<-done

				// The held tunnel has no device. A live probe would request
				// peer validation on failure, a canceled one must not.
				require.Empty(t, srv.validatePeersNow)
			})
		})
	}
}
