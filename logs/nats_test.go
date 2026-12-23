package logs

import (
	"bufio"
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
)

type logServer struct{ net.Conn }

func (s logServer) InProcessConn() (net.Conn, error) { return s.Conn, nil }

func TestNatsStreamClosesConnection(t *testing.T) {
	for _, tc := range []struct {
		name string
		app  string
		want error
	}{
		{"canceled", "app", context.Canceled},
		{"subscribe failure", "invalid subject", nats.ErrBadSubject},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, server := net.Pipe()
			defer server.Close()
			// Complete the NATS handshake and consume subscription traffic.
			go func() {
				io.WriteString(server, "INFO {}\r\n")
				lines := bufio.NewScanner(server)
				for lines.Scan() {
					if strings.HasPrefix(lines.Text(), "PING") {
						io.WriteString(server, "PONG\r\n")
					}
				}
			}()
			nc, err := nats.Connect("", nats.InProcessServer(logServer{client}), nats.NoReconnect())
			require.NoError(t, err)
			defer nc.Close()
			stream := &natsLogStream{nc: nc}
			ctx, cancel := context.WithCancel(t.Context())
			entries := stream.Stream(ctx, &LogOptions{AppName: tc.app})
			cancel()
			select {
			case _, ok := <-entries:
				require.False(t, ok)
			case <-time.After(2 * time.Second):
				t.Fatal("stream did not finish")
			}
			require.ErrorIs(t, stream.Err(), tc.want)
			require.True(t, nc.IsClosed())
		})
	}
}
