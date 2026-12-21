package ssh

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

func TestHandshakeEOFRecoversBeforeSSHCommand(t *testing.T) {
	ctx, root, _ := sshDiagnosticRecorder(t)
	defer root.End()
	client, signer := sshDiagnosticClient(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	client.Addr = listener.Addr().String()
	defer client.Close()

	var dials atomic.Int32
	baseDial := client.Dial
	client.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		require.Equal(t, listener.Addr().String(), addr)
		dials.Add(1)
		return baseDial(ctx, network, addr)
	}
	serverDone := make(chan struct {
		first, second string
		err           error
	}, 1)
	go func() {
		var result struct {
			first, second string
			err           error
		}
		defer func() { serverDone <- result }()
		first, err := listener.Accept()
		if err != nil {
			result.err = err
			return
		}
		_ = first.SetDeadline(time.Now().Add(5 * time.Second))
		result.first, err = bufio.NewReader(first).ReadString('\n')
		_ = first.Close()
		if err != nil {
			result.err = err
			return
		}
		second, err := listener.Accept()
		if err != nil {
			result.err = err
			return
		}
		defer second.Close()
		_ = second.SetDeadline(time.Now().Add(5 * time.Second))
		config := &gossh.ServerConfig{NoClientAuth: true}
		config.AddHostKey(signer)
		server, channels, requests, err := gossh.NewServerConn(second, config)
		if err != nil {
			result.err = err
			return
		}
		defer server.Close()
		result.second = string(server.ClientVersion())
		go gossh.DiscardRequests(requests)
		channelRequest, ok := <-channels
		if !ok {
			result.err = errors.New("missing SSH session")
			return
		}
		channel, channelRequests, err := channelRequest.Accept()
		if err != nil {
			result.err = err
			return
		}
		defer channel.Close()
		for request := range channelRequests {
			if request.Type != "exec" {
				_ = request.Reply(true, nil)
				continue
			}
			_ = request.Reply(true, nil)
			_, _ = io.WriteString(channel, "recovered")
			_, _ = channel.SendRequest("exit-status", false, gossh.Marshal(struct{ Status uint32 }{}))

			return
		}
		result.err = errors.New("missing SSH exec request")
	}()

	require.NoError(t, client.Connect(ctx))
	var output bytes.Buffer
	require.NoError(t, client.Shell(ctx, &SessionIO{Stdout: testWriteCloser{&output}}, "true", SessionTarget{}))
	require.Equal(t, "recovered", output.String())
	require.EqualValues(t, 2, dials.Load())
	result := <-serverDone
	require.NoError(t, result.err)
	require.Contains(t, result.first, "fly-attempt=")
	require.Contains(t, result.second, "fly-attempt=")
	require.NotEqual(t, strings.TrimSpace(result.first), result.second)
}

func TestHandshakeEOFExhaustionAndAuthRefusal(t *testing.T) {
	for _, tc := range []struct {
		name      string
		partial   bool
		wantDials int32
		wantErr   error
	}{
		{name: "persistent EOF", wantDials: 2, wantErr: io.EOF},
		{name: "partial packet", partial: true, wantDials: 2, wantErr: io.ErrUnexpectedEOF},
		{name: "authentication refusal", wantDials: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, signer := sshDiagnosticClient(t)
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer listener.Close()
			client.Addr = listener.Addr().String()
			var dials atomic.Int32
			baseDial := client.Dial
			client.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
				dials.Add(1)
				return baseDial(ctx, network, addr)
			}
			done := make(chan struct{}, 1)
			go func() {
				defer func() { done <- struct{}{} }()
				for range tc.wantDials {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
					if tc.wantErr != nil {
						_, _ = bufio.NewReader(conn).ReadString('\n')
						if tc.partial {
							// End the stream halfway through the first packet length.
							_, _ = io.WriteString(conn, "SSH-2.0-test\r\n\x00\x00")
							_ = conn.(*net.TCPConn).CloseWrite()
							_, _ = io.Copy(io.Discard, conn)
						}
						_ = conn.Close()

						continue
					}
					config := &gossh.ServerConfig{PublicKeyCallback: func(gossh.ConnMetadata, gossh.PublicKey) (*gossh.Permissions, error) {
						return nil, errors.New("denied")
					}}
					config.AddHostKey(signer)
					_, _, _, _ = gossh.NewServerConn(conn, config)
					_ = conn.Close()
				}
			}()
			err = client.Connect(t.Context())
			require.Error(t, err)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NotErrorIs(t, err, io.EOF)
			}
			require.Equal(t, tc.wantDials, dials.Load())
			<-done
		})
	}
}

func TestDialEOFIsNotRetried(t *testing.T) {
	client, _ := sshDiagnosticClient(t)
	var dials atomic.Int32
	client.Dial = func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		return nil, io.EOF
	}
	require.ErrorIs(t, client.Connect(t.Context()), io.EOF)
	require.EqualValues(t, 1, dials.Load())
}
