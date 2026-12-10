package imgsrc

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	dockerclient "github.com/docker/docker/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDialDockerBuildkitRetriesEOF(t *testing.T) {
	const upgraded = "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n"
	for _, tc := range []struct {
		name      string
		dialErr   error
		responses []string
		wantDials int
		wantErr   error
	}{
		{name: "dial EOF", dialErr: fmt.Errorf("handshake: %w", io.EOF), responses: []string{upgraded}, wantDials: 2},
		{name: "truncated upgrade", responses: []string{"HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\n", upgraded}, wantDials: 2},
		{name: "persistent EOF", responses: []string{""}, wantDials: 3, wantErr: io.ErrUnexpectedEOF},
		{name: "EOF after upgrade", responses: []string{upgraded}, wantDials: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts := 0
			docker, err := dockerclient.NewClientWithOpts(dockerclient.WithHost("tcp://builder.test:2375"), dockerclient.WithDialContext(func(context.Context, string, string) (net.Conn, error) {
				attempts++
				if attempts == 1 && tc.dialErr != nil {
					return nil, tc.dialErr
				}
				response := tc.responses[0]
				if attempts > 1 {
					response = tc.responses[len(tc.responses)-1]
				}
				client, server := net.Pipe()
				go func() {
					defer server.Close()
					req, err := http.ReadRequest(bufio.NewReader(server))
					if assert.NoError(t, err) {
						assert.Equal(t, "/grpc", req.URL.Path)
						_, _ = io.WriteString(server, response)
					}
				}()

				return client, nil
			}))
			require.NoError(t, err)
			defer docker.Close()

			conn, err := dialDockerBuildkit(t.Context(), docker, "", nil)
			require.ErrorIs(t, err, tc.wantErr)
			if tc.wantErr == nil {
				defer conn.Close()
				_, err := conn.Read(make([]byte, 1))
				require.ErrorIs(t, err, io.EOF)
			} else {
				require.Nil(t, conn)
			}
			require.Equal(t, tc.wantDials, attempts)
		})
	}
}

func TestDialDockerBuildkitStopsRetryingWhenContextEnds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		context func(context.Context) (context.Context, context.CancelFunc)
		endDial func(context.CancelFunc)
		wantErr error
	}{
		{"canceled", context.WithCancel, func(cancel context.CancelFunc) { cancel() }, context.Canceled},
		{"deadline", func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, 30*time.Millisecond)
		}, func(context.CancelFunc) {}, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := tc.context(t.Context())
			defer cancel()
			attempts := 0
			docker, err := dockerclient.NewClientWithOpts(dockerclient.WithHost("tcp://builder.test:2375"), dockerclient.WithDialContext(func(context.Context, string, string) (net.Conn, error) {
				attempts++
				tc.endDial(cancel)
				return nil, io.EOF
			}))
			require.NoError(t, err)
			defer docker.Close()

			conn, err := dialDockerBuildkit(ctx, docker, "", nil)
			require.Nil(t, conn)
			require.ErrorIs(t, err, tc.wantErr)
			require.Equal(t, 1, attempts)
		})
	}
}

func TestRunBuildKitBuildCancelsStalledUpgrade(t *testing.T) {
	dir := t.TempDir()
	dockerfile := filepath.Join(dir, "Dockerfile")
	require.NoError(t, os.WriteFile(dockerfile, []byte("FROM scratch\n"), 0600))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	peerErr := make(chan error, 1)
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	require.NoError(t, server.SetDeadline(time.Now().Add(3*time.Second)))
	go func() {
		defer server.Close()
		reader := bufio.NewReader(server)
		if _, err := http.ReadRequest(reader); err != nil {
			peerErr <- err
			return
		}
		cancel()
		_, err := reader.ReadByte()
		peerErr <- err
	}()
	docker, err := dockerclient.NewClientWithOpts(dockerclient.WithHost("tcp://builder.test:2375"), dockerclient.WithDialContext(func(context.Context, string, string) (net.Conn, error) {
		return client, nil
	}))
	require.NoError(t, err)
	defer docker.Close()

	_, err = runBuildKitBuild(ctx, docker, ImageOptions{WorkingDir: dir}, dockerfile, nil, false)
	require.ErrorIs(t, <-peerErr, io.EOF)
	require.Error(t, err)
}
