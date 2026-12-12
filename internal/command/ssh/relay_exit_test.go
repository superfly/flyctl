package ssh

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net"
	"testing"

	pkgerrors "github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/flyerr"
	gossh "golang.org/x/crypto/ssh"
)

func TestRelayRemoteExit(t *testing.T) {
	for _, tc := range []struct {
		name string
		exit func(gossh.Channel)
		want int
	}{
		{"exit status", sendExitStatus(3), 3},
		{"killed by a signal", sendExitSignal("INT"), 130},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := relayRemoteExit(pkgerrors.Wrap(runRemote(t, tc.exit), "ssh shell"))

			var exitErr *flyerr.ExitCodeError
			require.ErrorAs(t, err, &exitErr)
			require.Equal(t, tc.want, exitErr.Code)
		})
	}

	t.Run("an exit with no status is still a failure", func(t *testing.T) {
		err := relayRemoteExit(&gossh.ExitError{})

		var exitErr *flyerr.ExitCodeError
		require.ErrorAs(t, err, &exitErr)
		require.Equal(t, 255, exitErr.Code)
	})

	t.Run("other errors stay errors", func(t *testing.T) {
		for _, original := range []error{
			errors.New("connection reset by peer"),
			pkgerrors.Wrap(&gossh.ExitMissingError{}, "ssh shell"),
		} {
			require.Same(t, original, relayRemoteExit(original))
		}
	})
}

func sendExitStatus(status uint32) func(gossh.Channel) {
	return func(ch gossh.Channel) {
		payload := binary.BigEndian.AppendUint32(nil, status)
		_, _ = ch.SendRequest("exit-status", false, payload)
	}
}

func sendExitSignal(signal string) func(gossh.Channel) {
	return func(ch gossh.Channel) {
		_, _ = ch.SendRequest("exit-signal", false, gossh.Marshal(struct {
			Signal     string
			CoreDumped bool
			Error      string
			Lang       string
		}{Signal: signal}))
	}
}

// runRemote runs a command against an in-process SSH server that ends it
// with exit and returns the error the client's session reports.
func runRemote(t *testing.T, exit func(gossh.Channel)) error {
	t.Helper()

	client := remoteTestClient(t, exit)

	session, err := client.NewSession()
	require.NoError(t, err)

	return session.Run("false")
}

// A nil exit makes the server refuse the exec request.
func remoteTestClient(t *testing.T, exit func(gossh.Channel)) *gossh.Client {
	t.Helper()

	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := gossh.NewSignerFromKey(key)
	require.NoError(t, err)

	serverConfig := &gossh.ServerConfig{NoClientAuth: true}
	serverConfig.AddHostKey(signer)

	// A loopback listener, not net.Pipe: both ends write their version string
	// first, which deadlocks on an unbuffered pipe.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { listener.Close() })

	go func() {
		serverConn, err := listener.Accept()
		if err != nil {
			return
		}
		defer serverConn.Close()

		_, chans, reqs, err := gossh.NewServerConn(serverConn, serverConfig)
		if err != nil {
			return
		}
		go gossh.DiscardRequests(reqs)

		for newChannel := range chans {
			ch, chReqs, err := newChannel.Accept()
			if err != nil {
				return
			}
			go func() {
				for req := range chReqs {
					accepted := req.Type == "exec" && exit != nil
					_ = req.Reply(accepted, nil)
					if accepted {
						exit(ch)
						ch.Close()
					}
				}
			}()
		}
	}()

	clientConn, err := net.Dial("tcp", listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { clientConn.Close() })

	conn, chans, reqs, err := gossh.NewClientConn(clientConn, "test", &gossh.ClientConfig{
		User:            "root",
		HostKeyCallback: gossh.InsecureIgnoreHostKey(), //nolint:gosec // in-process test server
	})
	require.NoError(t, err)

	client := gossh.NewClient(conn, chans, reqs)
	t.Cleanup(func() { client.Close() })

	return client
}
