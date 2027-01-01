package ssh

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/wg"
	gossh "golang.org/x/crypto/ssh"
)

// Exercise the console entry point through app lookup, the agent tunnel,
// Machine selection, certificate issuance, and a real SSH exec.
func TestConsoleRecoversFromSelectedMachineHandshakeEOF(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	completed, hostSigner := serveConsoleSSH(t, listener, true)
	var tunnelConnects atomic.Int32
	startConsoleRecoveryAgent(t, listener.Addr().String(), &tunnelConnects, nil)
	ctx := consoleRecoveryContext(t, hostSigner)
	require.NoError(t, runConsole(ctx))
	require.NoError(t, <-completed)
	require.EqualValues(t, 2, tunnelConnects.Load())
}

func TestConsoleRetriesDNSDialTimeout(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	completed, hostSigner := serveConsoleSSH(t, listener, false)
	var probes, tunnelConnects atomic.Int32
	startConsoleRecoveryAgent(t, listener.Addr().String(), &tunnelConnects, func() string {
		if probes.Add(1) == 1 {
			return `Error contacting Fly.io API when probing "demo": dial: i/o timeout`
		}
		return ""
	})
	ctx := consoleRecoveryContext(t, hostSigner)
	require.NoError(t, runConsole(ctx))
	require.NoError(t, <-completed)
	require.EqualValues(t, 2, probes.Load())
	require.EqualValues(t, 1, tunnelConnects.Load())
}

func serveConsoleSSH(t *testing.T, listener net.Listener, dropFirst bool) (<-chan error, gossh.Signer) {
	t.Helper()
	_, hostKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	hostSigner, err := gossh.NewSignerFromKey(hostKey)
	require.NoError(t, err)
	completed := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			completed <- err
			return
		}
		if dropFirst {
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			_, err = bufio.NewReader(conn).ReadString('\n')
			_ = conn.Close()
			if err != nil {
				completed <- err
				return
			}
			conn, err = listener.Accept()
			if err != nil {
				completed <- err
				return
			}
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		serverConfig := &gossh.ServerConfig{NoClientAuth: true}
		serverConfig.AddHostKey(hostSigner)
		server, channels, requests, err := gossh.NewServerConn(conn, serverConfig)
		if err != nil {
			completed <- err
			return
		}
		defer server.Close()
		go gossh.DiscardRequests(requests)
		channelRequest, ok := <-channels
		if !ok {
			completed <- errors.New("missing SSH session")
			return
		}
		channel, channelRequests, err := channelRequest.Accept()
		if err != nil {
			completed <- err
			return
		}
		for request := range channelRequests {
			if err := request.Reply(true, nil); err != nil {
				completed <- err
				return
			}
			if request.Type != "exec" {
				continue
			}
			if _, err := channel.SendRequest("exit-status", false, gossh.Marshal(struct{ Status uint32 }{})); err != nil {
				completed <- err
				return
			}
			if err := channel.Close(); err != nil {
				completed <- err
				return
			}

			// Keep the tunnel open until the client reads exit-status and
			// answers the channel close, bounded by the connection deadline.
			gossh.DiscardRequests(channelRequests)
			completed <- nil

			return
		}
		completed <- errors.New("missing SSH exec request")
	}()

	return completed, hostSigner
}

func consoleRecoveryContext(t *testing.T, hostSigner gossh.Signer) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	streams, _, _, _ := iostreams.Test()
	ctx = iostreams.NewContext(ctx, streams)
	ctx = config.NewContext(ctx, &config.Config{Tokens: new(tokens.Tokens)})
	command := newConsole()
	require.NoError(t, command.ParseFlags([]string{"-C", "true"}))
	ctx = flag.NewContext(appconfig.WithName(ctx, "ssh-recovery-test"), command.Flags())
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		GetAppFunc: func(_ context.Context, name string) (*flaps.App, error) {
			return &flaps.App{Name: name, Organization: flaps.AppOrganizationInfo{Slug: "demo"}}, nil
		},
		ListActiveFunc: func(context.Context, string) ([]*fly.Machine, error) {
			return []*fly.Machine{{ID: "machine", State: "started", PrivateIP: "fdaa::1", Config: &fly.MachineConfig{}}}, nil
		},
	})
	ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
		GetOrganizationFunc: func(context.Context, string) (*uiex.Organization, error) {
			return &uiex.Organization{ID: "org-id", Slug: "demo"}, nil
		},
	})
	ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
		IssueSSHCertificateFunc: func(_ context.Context, _ string, _ []string, _ []string, _ *int, publicKey ed25519.PublicKey) (*fly.IssuedCertificate, error) {
			key, err := gossh.NewPublicKey(publicKey)
			if err != nil {
				return nil, err
			}
			cert := &gossh.Certificate{Key: key, CertType: gossh.UserCert, ValidPrincipals: []string{"root"}, ValidAfter: uint64(time.Now().Add(-time.Minute).Unix()), ValidBefore: uint64(time.Now().Add(time.Hour).Unix())}
			if err := cert.SignCert(rand.Reader, hostSigner); err != nil {
				return nil, err
			}

			return &fly.IssuedCertificate{Certificate: string(gossh.MarshalAuthorizedKey(cert))}, nil
		},
	})

	return ctx
}

func startConsoleRecoveryAgent(t *testing.T, sshAddress string, connects *atomic.Int32, probe func() string) {
	t.Helper()
	sockDir, err := os.MkdirTemp("", "fly-agent-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	listener, err := net.Listen("unix", sockDir+"/agent.sock")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	t.Setenv(agent.SocketPathEnvKey, listener.Addr().String())
	t.Setenv(agent.TokenModeEnvKey, "1")
	ping, err := json.Marshal(agent.PingResponse{PID: 1, Version: buildinfo.Version().String(), TokenMode: true})
	require.NoError(t, err)
	establish, err := json.Marshal(agent.EstablishResponse{WireGuardState: &wg.WireGuardState{Org: "demo"}, TunnelConfig: &wg.Config{}})
	require.NoError(t, err)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				var size [2]byte
				if _, err := io.ReadFull(conn, size[:]); err != nil {
					return
				}
				message := make([]byte, binary.LittleEndian.Uint16(size[:]))
				if _, err := io.ReadFull(conn, message); err != nil {
					return
				}
				switch request := string(message); {
				case request == "ping":
					writeAgentReply(conn, "ok "+string(ping))
				case request == "establish demo ":
					writeAgentReply(conn, "ok "+string(establish))
				case strings.HasPrefix(request, "probe "):
					if probe != nil {
						if reply := probe(); reply != "" {
							writeAgentReply(conn, "err "+reply)
							return
						}
					}
					writeAgentReply(conn, "ok")
				case strings.HasPrefix(request, "connect "):
					connects.Add(1)
					remote, err := net.Dial("tcp", sshAddress)
					if err != nil {
						writeAgentReply(conn, "err "+err.Error())
						return
					}
					defer remote.Close()
					writeAgentReply(conn, "ok")
					go func() { _, _ = io.Copy(remote, conn); _ = remote.Close() }()
					_, _ = io.Copy(conn, remote)
				default:
					writeAgentReply(conn, "err unexpected agent request")
				}
			}()
		}
	}()
}

func writeAgentReply(conn net.Conn, payload string) {
	var size [2]byte
	binary.LittleEndian.PutUint16(size[:], uint16(len(payload)))
	_, _ = conn.Write(size[:])
	_, _ = io.WriteString(conn, payload)
}
