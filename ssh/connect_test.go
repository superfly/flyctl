package ssh

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func connectTestClient(t *testing.T) *Client {
	t.Helper()

	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	cert := &ssh.Certificate{
		Key:             signer.PublicKey(),
		CertType:        ssh.UserCert,
		ValidPrincipals: []string{"test"},
		ValidBefore:     ssh.CertTimeInfinity,
	}
	require.NoError(t, cert.SignCert(rand.Reader, signer))

	return &Client{
		User:        "test",
		PrivateKey:  string(MarshalED25519PrivateKey(key, "test")),
		Certificate: string(ssh.MarshalAuthorizedKey(cert)),
	}
}

func TestConnectInterruptedHandshake(t *testing.T) {
	for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(want.Error(), func(t *testing.T) {
			client := connectTestClient(t)
			// synctest also fails if a handshake goroutine is left waiting to send.
			synctest.Test(t, func(t *testing.T) {
				local, peer := net.Pipe()
				defer peer.Close()
				client.Dial = func(context.Context, string, string) (net.Conn, error) { return local, nil }
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				result := make(chan error, 1)
				go func() { result <- client.Connect(ctx) }()

				// Withhold the server banner once negotiation has started.
				banner, err := bufio.NewReader(peer).ReadString('\n')
				require.NoError(t, err)
				require.Contains(t, banner, "SSH-2.0-")
				if want == context.Canceled {
					cancel()
				}
				<-ctx.Done()
				select {
				case err := <-result:
					require.Equal(t, want, err)
				case <-time.After(time.Second):
					t.Fatal("Connect did not return after cancellation")
				}
				require.Nil(t, client.Client)
				require.Nil(t, client.conn)
				peer.SetReadDeadline(time.Now().Add(time.Second))
				_, err = peer.Read(make([]byte, 1))
				require.ErrorIs(t, err, io.EOF)
			})
		})
	}
}
