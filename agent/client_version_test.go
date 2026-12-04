//go:build !windows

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
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/agent/internal/proto"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/version"
)

func TestReplaceAgent(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }
	release := func(d int) version.Version { return version.New(day(d), "", 0) }

	cases := []struct {
		name         string
		cli, running version.Version
		want         bool
	}{
		{"same version", release(2), release(2), false},
		{"agent is older", release(2), release(1), true},
		{"agent is newer", release(1), release(2), false},
		{"go run build next to an older agent", version.New(day(2), "dev", 2), release(1), false},
		{"go run build next to a newer go run agent", version.New(day(1), "dev", 1), version.New(day(2), "dev", 2), false},
		{"make build next to an older agent", version.New(day(2), "my-branch", 2), release(1), true},
		{"make build next to a newer make build agent", version.New(day(1), "my-branch", 1), version.New(day(2), "other-branch", 2), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, replaceAgent(tc.cli, tc.running))
		})
	}

	// Two versions on one machine must settle on one agent, not take turns
	// replacing each other's.
	a, b := release(1), release(2)
	require.False(t, replaceAgent(a, b) && replaceAgent(b, a))
}

// An older flyctl keeps using a newer background agent instead of shutting
// it down under the commands of the newer flyctl that started it.
func TestEstablishKeepsANewerAgent(t *testing.T) {
	dir, err := os.MkdirTemp("", "ag-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "agent.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)

	// newer than any flyctl this test runs as
	const newer = "9999.1.1"

	requests := make(chan string, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			func() {
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(5 * time.Second))

				packet, err := proto.Read(conn)
				if err == nil && strings.HasPrefix(string(packet), "set-token ") {
					if err = proto.Write(conn, "ok"); err == nil {
						packet, err = proto.Read(conn)
					}
				}
				if err != nil {
					t.Error(err)
					return
				}
				requests <- string(packet)

				body, err := json.Marshal(PingResponse{Version: newer, Background: true, TokenMode: true})
				if err != nil {
					t.Error(err)
					return
				}
				if err := proto.Write(conn, "ok", string(body)); err != nil {
					t.Error(err)
				}
			}()
		}
	}()
	t.Cleanup(func() { listener.Close(); <-done })
	t.Setenv(SocketPathEnvKey, socket)

	ctx := config.NewContext(context.Background(), &config.Config{Tokens: tokens.Parse("fo1_a")})
	client, err := Establish(ctx, &mock.Client{})

	require.NoError(t, err)
	require.Equal(t, socket, client.address)
	require.Equal(t, "ping", <-requests)
	require.Empty(t, requests, "the newer agent must not be killed")
}
