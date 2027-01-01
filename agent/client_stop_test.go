//go:build !windows

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/agent/internal/proto"
	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/config"
)

const oldAgentVersion = "9999.1.1"

// Commands run side by side after an upgrade all ping the same old agent. The
// ones that lose the race to stop it should still go on to use a new agent.
func TestEstablishWhenTheOldAgentIsAlreadyStopping(t *testing.T) {
	// Establish gets as far as the start lock, which the test holds.
	triedToStart := func(t *testing.T, err error) { require.ErrorAs(t, err, new(alreadyStartingError)) }

	for _, tc := range []struct {
		name string
		// agents plays the old agent, and the new one if there is one.
		agents func(old net.Listener) error
		check  func(t *testing.T, err error)
	}{
		{
			name: "socket removed",
			agents: func(old net.Listener) error {
				ping, err := acceptRequest(old, "ping")
				if err != nil {
					return err
				}
				_ = old.Close()

				return replyToPing(ping, oldAgentVersion)
			},
			check: triedToStart,
		},
		{
			name: "hung up before replying",
			agents: func(old net.Listener) error {
				kill, err := pingedThenKilled(old)
				if err != nil {
					return err
				}
				_ = old.Close()

				return kill.Close()
			},
			check: triedToStart,
		},
		{
			name: "new agent ready while its command holds the start lock",
			agents: func(old net.Listener) error {
				kill, err := pingedThenKilled(old)
				if err != nil {
					return err
				}
				_ = old.Close()
				started, err := listenAt(old.Addr().String())
				if err != nil {
					return err
				}
				defer started.Close()
				_ = kill.Close()

				ping, err := acceptRequest(started, "ping")
				if err != nil {
					return err
				}

				return replyToPing(ping, buildinfo.Version().String())
			},
			check: func(t *testing.T, err error) { require.NoError(t, err) },
		},
		{
			name: "broken reply",
			agents: func(old net.Listener) error {
				kill, err := pingedThenKilled(old)
				if err != nil {
					return err
				}
				defer kill.Close()
				// A frame cut short is not how an agent shuts down.
				_, err = kill.Write([]byte{2, 0, 'o'})

				return err
			},
			check: func(t *testing.T, err error) { require.ErrorContains(t, err, "failed stopping agent") },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A short path: unix socket paths are limited to about 100 bytes.
			dir, err := os.MkdirTemp("", "stop-")
			require.NoError(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			socket := filepath.Join(dir, "agent.sock")
			t.Setenv(SocketPathEnvKey, socket)
			t.Setenv(IsolatedEnvKey, "0")

			// Starting an agent would run this test binary again. Holding the
			// start lock, as another command would, keeps Establish from it.
			unlock, err := lock(t.Context())
			require.NoError(t, err)
			defer func() { _ = unlock() }()

			old, err := listenAt(socket)
			require.NoError(t, err)
			defer old.Close()
			played := make(chan error, 1)
			go func() { played <- tc.agents(old) }()

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			ctx = config.NewContext(ctx, &config.Config{Tokens: tokens.Parse("fo1_a")})

			c, err := Establish(ctx, nil)
			tc.check(t, err)
			require.Equal(t, err == nil, c != nil)
			require.NoError(t, <-played)
		})
	}
}

// listenAt listens on socket. Accept gives up after a while, so a request that
// never comes can't hang the test.
func listenAt(socket string) (net.Listener, error) {
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return nil, err
	}

	return l, l.SetDeadline(time.Now().Add(10 * time.Second))
}

// acceptRequest accepts a connection and reads the request on it, past the
// tokens a client sends first. An empty want stops before replying to those.
func acceptRequest(l net.Listener, want string) (net.Conn, error) {
	conn, err := l.Accept()
	if err != nil {
		return nil, err
	}
	err = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	packet, err := proto.Read(conn)
	if err == nil && !strings.HasPrefix(string(packet), "set-token ") {
		err = fmt.Errorf("got %q, want tokens", packet)
	}
	if err == nil && want != "" {
		if err = proto.Write(conn, "ok"); err == nil {
			packet, err = proto.Read(conn)
		}
		if err == nil && string(packet) != want {
			err = fmt.Errorf("got %q, want %q", packet, want)
		}
	}
	if err != nil {
		return nil, errors.Join(err, conn.Close())
	}

	return conn, nil
}

// replyToPing answers as a background agent of the given version, then hangs up.
func replyToPing(conn net.Conn, version string) error {
	// TokenMode skips the peer check, which would need an API client.
	return replyToPingResponse(conn, PingResponse{Version: version, Background: true, TokenMode: true})
}

func replyToPingResponse(conn net.Conn, response PingResponse) error {
	defer conn.Close()

	reply, err := json.Marshal(response)
	if err != nil {
		return err
	}

	return proto.Write(conn, "ok", string(reply))
}

// pingedThenKilled answers a ping as the old agent, and returns the connection
// that is meant to stop it with the client still waiting for a reply.
func pingedThenKilled(old net.Listener) (net.Conn, error) {
	ping, err := acceptRequest(old, "ping")
	if err != nil {
		return nil, err
	}
	if err := replyToPing(ping, oldAgentVersion); err != nil {
		return nil, err
	}

	return acceptRequest(old, "")
}
