// Package agenttest provides a local agent for tunnel setup tests.
package agenttest

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/agent/internal/proto"
	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/wg"
)

// Start accepts the expected establish request and optionally fails the probe.
func Start(t *testing.T, wantEstablish, probeReply string) {
	t.Helper()
	StartWithProbe(t, wantEstablish, func() string { return probeReply })
}

// StartWithProbe calls probe on each request. An empty reply means success.
func StartWithProbe(t *testing.T, wantEstablish string, probe func() string) {
	t.Helper()
	start(t, wantEstablish, "", probe)
}

// StartWithEstablishError fails tunnel setup before the first probe.
func StartWithEstablishError(t *testing.T, wantEstablish, message string) {
	t.Helper()
	start(t, wantEstablish, message, func() string { return "" })
}

func start(t *testing.T, wantEstablish, establishError string, probe func() string) {
	t.Helper()

	sockDir, err := os.MkdirTemp("", "fly-agent-test-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	sockPath := filepath.Join(sockDir, "agent.sock")
	listener, err := net.Listen("unix", sockPath)
	// Some Windows hosts lack a Unix socket provider. Binding and path
	// errors on hosts that can create sockets should still fail the test.
	var socketErr *os.SyscallError
	if runtime.GOOS == "windows" && errors.As(err, &socketErr) && socketErr.Syscall == "socket" {
		t.Skipf("cannot listen on a Unix socket on this Windows host: %v", err)
	}
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	t.Setenv(agent.SocketPathEnvKey, sockPath)
	t.Setenv(agent.TokenModeEnvKey, "1")

	pingPayload, err := json.Marshal(agent.PingResponse{
		PID:       1,
		Version:   buildinfo.Version().String(),
		TokenMode: true,
	})
	require.NoError(t, err)

	estPayload, err := json.Marshal(agent.EstablishResponse{
		WireGuardState: &wg.WireGuardState{Org: "acme"},
		TunnelConfig:   &wg.Config{},
	})
	require.NoError(t, err)

	var establishes atomic.Int32
	t.Cleanup(func() {
		if n := establishes.Load(); n != 1 {
			t.Errorf("received %q %d times, want once", wantEstablish, n)
		}
	})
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
				case msg == wantEstablish:
					establishes.Add(1)
					if establishError != "" {
						_ = proto.Write(conn, "err", establishError)
					} else {
						_ = proto.Write(conn, "ok", string(estPayload))
					}
				case strings.HasPrefix(msg, "probe "):
					if probeReply := probe(); probeReply == "" {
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
