//go:build !windows

package agent

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/agent/internal/proto"
	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/wg"
)

func TestMain(m *testing.M) {
	if os.Getenv("FLY_AGENT_TEST_SERVE") == "1" && len(os.Args) == 4 && os.Args[1] == "agent" && os.Args[2] == "run" {
		if err := serveTestAgent(); err != nil {
			_ = os.WriteFile(os.Args[3], []byte(err.Error()), 0o600)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if os.Getenv("FLY_AGENT_TEST_DUPLICATE") == "1" && len(os.Args) == 4 && os.Args[1] == "agent" && os.Args[2] == "run" {
		// Like a child that cannot acquire the daemon lock, leave the
		// replacement serving the socket instead of running tests again.
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func serveTestAgent() error {
	l, err := listenAt(PathToSocket())
	if err != nil {
		return err
	}
	defer l.Close()
	// Startup polling and the caller's readiness check each ping this child.
	for range 2 {
		ping, err := acceptRequest(l, "ping")
		if err != nil {
			return err
		}
		if err := replyToPing(ping, buildinfo.Version().String()); err != nil {
			return err
		}
	}

	return nil
}

func TestEstablishStartsSameExecutableInLaterSecond(t *testing.T) {
	t.Setenv("FLY_CONFIG_DIR", t.TempDir())
	flyctl.InitConfig()
	t.Setenv(IsolatedEnvKey, "0")
	t.Setenv("FLY_AGENT_TEST_SERVE", "1")
	dir, err := os.MkdirTemp("", "dev-agent-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "agent.sock")
	t.Setenv(SocketPathEnvKey, socket)

	old, err := listenAt(socket)
	require.NoError(t, err)
	defer old.Close()
	played := make(chan error, 1)
	go func() {
		kill, err := pingedThenKilled(old)
		if err == nil {
			_ = old.Close()
			err = kill.Close()
		}
		played <- err
	}()

	// Unstamped development versions are derived at process init.
	// Force the child to initialize in a later second than this parent.
	time.Sleep(time.Until(time.Unix(time.Now().Unix()+1, 0)) + 50*time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	ctx = config.NewContext(ctx, &config.Config{Tokens: tokens.Parse("fo1_a")})
	c, err := Establish(ctx, nil)
	require.NoError(t, <-played)
	require.NoError(t, err)
	require.NotNil(t, c)
	_, err = c.Ping(ctx)
	require.NoError(t, err)
}

func TestEstablishChecksVersionAfterInitialStartLockContention(t *testing.T) {
	dir, err := os.MkdirTemp("", "initial-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "agent.sock")
	t.Setenv(SocketPathEnvKey, socket)
	t.Setenv(IsolatedEnvKey, "0")
	t.Setenv(TokenModeEnvKey, "1")
	unlock, err := lock(t.Context())
	require.NoError(t, err)
	defer unlock()
	l, err := listenAt(socket)
	require.NoError(t, err)
	defer l.Close()
	played := make(chan error, 1)
	go func() {
		ping, err := acceptRequest(l, "ping")
		if err == nil {
			err = proto.Write(ping, "err starting")
			_ = ping.Close()
		}
		if err == nil {
			ping, err = acceptRequest(l, "ping")
			if err == nil {
				err = replyToPing(ping, oldAgentVersion)
			}
		}
		played <- err
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx = config.NewContext(ctx, &config.Config{Tokens: tokens.Parse("fo1_a")})
	c, err := Establish(ctx, nil)
	require.NoError(t, <-played)
	require.Nil(t, c)
	require.ErrorAs(t, err, new(alreadyStartingError))
}

func TestEstablishReusesReplacementAcrossVersions(t *testing.T) {
	for _, busy := range []bool{false, true} {
		for _, duringStartup := range []bool{false, true} {
			for _, replacement := range []string{buildinfo.Version().String(), oldAgentVersion} {
				name := "available lock/"
				if busy {
					name = "busy lock/"
				}
				if duringStartup {
					name += "replacement during startup/"
				} else {
					name += "replacement already ready/"
				}
				t.Run(name+replacement, func(t *testing.T) {
					t.Setenv("FLY_CONFIG_DIR", t.TempDir())
					flyctl.InitConfig()
					t.Setenv("FLY_AGENT_TEST_DUPLICATE", "1")
					t.Setenv(IsolatedEnvKey, "0")
					dir, err := os.MkdirTemp("", "replace-")
					require.NoError(t, err)
					t.Cleanup(func() { _ = os.RemoveAll(dir) })
					socket := filepath.Join(dir, "agent.sock")
					t.Setenv(SocketPathEnvKey, socket)
					if busy {
						unlock, err := lock(t.Context())
						require.NoError(t, err)
						t.Cleanup(func() { _ = unlock() })
					}

					viper.Reset()
					t.Cleanup(viper.Reset)
					viper.Set(flyctl.ConfigWireGuardState, wg.States{
						"acme": {Peer: fly.CreatedWireGuardPeer{Peerip: "fdaa::dead"}},
					})
					web := &mock.Client{ValidateWireGuardPeersFunc: func(context.Context, []string) ([]string, error) {
						return []string{"fdaa::dead"}, nil
					}}

					old, err := listenAt(socket)
					require.NoError(t, err)
					played := make(chan error, 1)
					t.Cleanup(func() { _ = old.Close(); require.NoError(t, <-played) })
					go func() {
						played <- func() error {
							ping, err := acceptRequest(old, "ping")
							if err != nil {
								return err
							}
							if err := replyToPingResponse(ping, PingResponse{Version: oldAgentVersion, Background: true}); err != nil {
								return err
							}
							kill, err := acceptRequest(old, "")
							if err != nil {
								return err
							}
							defer kill.Close()
							_ = old.Close()
							next, err := listenAt(socket)
							if err != nil {
								return err
							}
							t.Cleanup(func() { _ = next.Close() })
							defer next.Close()
							_ = kill.Close() // Lose the stop reply after the socket changes hands.
							if duringStartup {
								// Recovery's first probe fails, so it must try the start
								// lock and then use the agent that answers afterward.
								probe, err := acceptRequest(next, "ping")
								if err != nil {
									return err
								}
								_ = probe.Close()
							}
							for {
								ping, err := acceptRequest(next, "ping")
								if errors.Is(err, net.ErrClosed) {
									return nil
								}
								if err != nil {
									return err
								}
								if err := replyToPingResponse(ping, PingResponse{
									Version: replacement, Background: true, TokenMode: true,
									ErrorDiagnostics: true, TunnelTracing: true,
								}); err != nil {
									return err
								}
							}
						}()
					}()

					ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
					defer cancel()
					ctx = config.NewContext(ctx, &config.Config{Tokens: tokens.Parse("fo1_a")})
					c, err := Establish(ctx, web)
					require.NoError(t, err)
					require.NotNil(t, c)
					require.Equal(t, []string{"fdaa::dead"}, c.rejectedPeerIPs)
					require.True(t, c.errorDiagnostics.Load())
					require.True(t, c.tunnelTracing.Load())
					// A different-version replacement must remain alive, and every
					// request it received must have been a ping, never another kill.
					_, err = newClient("unix", socket).Ping(ctx)
					require.NoError(t, err)
					if !duringStartup || busy {
						require.NoDirExists(t, filepath.Join(flyctl.ConfigDir(), "agent-logs"))
					} else {
						logs, err := os.ReadDir(filepath.Join(flyctl.ConfigDir(), "agent-logs"))
						require.NoError(t, err)
						require.Len(t, logs, 1, "must exercise the successful start path")
					}
				})
			}
		}
	}
}

func TestPingReadyFailures(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply func(net.Conn, context.CancelFunc) error
		want  error
	}{
		{"broken reply", func(c net.Conn, _ context.CancelFunc) error {
			return proto.Write(c, "not a ping reply")
		}, errInvalidResponse("not a ping reply")},
		{"truncated frame", func(c net.Conn, _ context.CancelFunc) error {
			_, err := c.Write([]byte{2, 0, 'o'})

			return err
		}, io.ErrUnexpectedEOF},
		{"canceled", func(c net.Conn, cancel context.CancelFunc) error {
			cancel()
			_, _ = io.Copy(io.Discard, c)

			return nil
		}, context.Canceled},
		{"unresponsive", func(c net.Conn, _ context.CancelFunc) error {
			_, _ = io.Copy(io.Discard, c)

			return nil
		}, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := os.MkdirTemp("", "probe-")
			require.NoError(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			l, err := listenAt(filepath.Join(dir, "agent.sock"))
			require.NoError(t, err)
			defer l.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ctx = config.NewContext(ctx, &config.Config{Tokens: tokens.Parse("fo1_a")})
			played := make(chan error, 1)
			go func() {
				c, err := acceptRequest(l, "ping")
				if err == nil {
					defer c.Close()
					err = tc.reply(c, cancel)
				}
				played <- err
			}()
			_, err = newClient("unix", l.Addr().String()).pingReady(ctx)
			if tc.name == "broken reply" {
				require.Equal(t, tc.want, err)
			} else {
				require.ErrorIs(t, err, tc.want)
			}
			require.NoError(t, <-played)
			if tc.name == "unresponsive" {
				require.NoError(t, ctx.Err(), "the one-second probe must expire before the caller")
			}
		})
	}
}
