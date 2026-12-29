package wg_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/agent/agenttest"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/iostreams"
	flyssh "github.com/superfly/flyctl/ssh"
	"github.com/superfly/flyctl/wg"
	"golang.org/x/crypto/ssh"
)

// Ensure tracing preserves token session recovery and records the handshake on the retry.
func TestWaitForTunnelAfterTokenSessionLoss(t *testing.T) {
	for _, direct := range []bool{true, false} {
		for _, psk := range []bool{true, false} {
			t.Run(fmt.Sprintf("direct=%t/psk=%t", direct, psk), func(t *testing.T) {
				testTokenSessionLoss(t, direct, psk)
			})
		}
	}
}

// The agent protocol carries DNS dial failures as text. A timed-out dial
// should get one more probe before the SSH command gives up.
func TestSSHAfterDNSDialTimeout(t *testing.T) {
	tunnel, listener, _ := wg.NewTokenProbeTunnel(t, true, false)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	ios, _, _, _ := iostreams.Test()
	ctx = iostreams.NewContext(ctx, ios)
	ctx = config.NewContext(ctx, &config.Config{Tokens: new(tokens.Tokens)})

	var probes atomic.Int32
	agenttest.StartWithProbe(t, "establish acme ", func() string {
		if probes.Add(1) == 2 {
			return `Error contacting Fly.io API when probing "acme": dial: i/o timeout`
		}
		_, err := tunnel.Probe(ctx)
		if err == nil {
			return ""
		}
		if errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("timed out (%w)", err)
		}

		return fmt.Sprintf(`Error contacting Fly.io API when probing "acme": %s`, err)
	})
	client, err := agent.DefaultClient(ctx)
	require.NoError(t, err)
	_, err = client.ConnectToTunnel(ctx, "acme", "", true)
	require.NoError(t, err)
	require.EqualValues(t, 1, probes.Load())
	require.NoError(t, client.WaitForTunnel(ctx, "acme", ""))
	require.EqualValues(t, 3, probes.Load())
	checkSSH(t, ctx, tunnel, listener)
}

func testTokenSessionLoss(t *testing.T, direct, psk bool) {
	tunnel, listener, reset := wg.NewTokenProbeTunnel(t, direct, psk)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	ios, _, _, _ := iostreams.Test()
	ctx = iostreams.NewContext(ctx, ios)
	ctx = config.NewContext(ctx, &config.Config{Tokens: new(tokens.Tokens)})
	var probes atomic.Int32
	var recovered atomic.Pointer[wg.TunnelTrace]
	agenttest.StartWithProbe(t, "establish acme ", func() string {
		probes.Add(1)
		probeCtx, tr := wg.WithTunnelTrace(ctx, "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
		_, err := tunnel.Probe(probeCtx)
		if tr.HandshakeRetry && err == nil {
			recovered.Store(tr)
		}
		if err == nil {
			return ""
		}
		// Preserve the error text used by the agent and its retry classifier.
		if errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("timed out (%w)", err)
		}

		return fmt.Sprintf(`Error contacting Fly.io API when probing "acme": %s`, err)
	})
	client, err := agent.DefaultClient(ctx)
	require.NoError(t, err)
	_, err = client.ConnectToTunnel(ctx, "acme", "", true)
	require.NoError(t, err)
	require.EqualValues(t, 1, probes.Swap(0))

	reset()
	require.NoError(t, client.WaitForTunnel(ctx, "acme", ""))
	require.EqualValues(t, 2, probes.Load(), "one timeout and one successful retry")
	tr := recovered.Load()
	require.NotNil(t, tr)
	require.True(t, tr.Token)
	require.Equal(t, !direct, tr.WebSocket)
	require.NotZero(t, tr.DNSExchange.Start)
	checkSSH(t, ctx, tunnel, listener)
}

func checkSSH(t *testing.T, ctx context.Context, tunnel *wg.Tunnel, listener net.Listener) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer)
	// SSH channel opens and server-side reads have no context of their own.
	deadline, _ := ctx.Deadline()
	var sessions, execs atomic.Int32
	go func() {
		c, err := listener.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.SetDeadline(deadline)
		conn, channels, requests, err := ssh.NewServerConn(c, cfg)
		if err != nil {
			return
		}
		defer conn.Close()
		go ssh.DiscardRequests(requests)
		for ch := range channels {
			sessions.Add(1)
			channel, reqs, err := ch.Accept()
			if err != nil {
				return
			}
			for req := range reqs {
				if req.Type != "exec" {
					_ = req.Reply(false, nil)
					continue
				}
				execs.Add(1)
				_ = req.Reply(true, nil)
				_, _ = channel.SendRequest("exit-status", false, []byte{0, 0, 0, 0})
				_ = channel.Close()

				break
			}
		}
	}()
	cert := &ssh.Certificate{
		Key: signer.PublicKey(), CertType: ssh.UserCert,
		ValidPrincipals: []string{"test"}, ValidBefore: ssh.CertTimeInfinity,
	}
	require.NoError(t, cert.SignCert(rand.Reader, signer))
	var dials atomic.Int32
	client := &flyssh.Client{
		Addr: listener.Addr().String(), User: "test",
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dials.Add(1)
			c, err := tunnel.DialContext(ctx, network, addr)
			if err == nil {
				_ = c.SetDeadline(deadline)
			}

			return c, err
		},
		Certificate: string(ssh.MarshalAuthorizedKey(cert)),
		PrivateKey:  string(flyssh.MarshalED25519PrivateKey(key, "test")),
	}
	defer client.Close()
	require.NoError(t, client.Shell(ctx, &flyssh.SessionIO{}, "true", flyssh.SessionTarget{}))
	require.EqualValues(t, 1, dials.Load())
	require.EqualValues(t, 1, sessions.Load())
	require.EqualValues(t, 1, execs.Load())
}
