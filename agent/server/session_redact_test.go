package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"log"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/agent/internal/proto"
	"github.com/superfly/flyctl/wg"
)

type replyConn struct {
	net.Conn
	wire bytes.Buffer
}

func (c *replyConn) Write(p []byte) (int, error) { return c.wire.Write(p) }

func TestEstablishReplyRedactsKeys(t *testing.T) {
	key := wg.PresharedKey{1, 2, 3, 4, 5}
	priv := wg.PrivateKey{6, 7, 8, 9}
	psk := base64.StdEncoding.EncodeToString(key[:])
	private := base64.StdEncoding.EncodeToString(priv[:])

	for _, tc := range []struct {
		name     string
		state    string
		config   *wg.PresharedKey
		wantPSKs int
	}{
		{"legacy", "", nil, 0},
		{"state only", psk, nil, 1},
		{"config only", "", &key, 1},
		{"both", psk, &key, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := agent.EstablishResponse{
				WireGuardState: &wg.WireGuardState{Org: "test-org", LocalPrivate: private, PresharedKey: tc.state},
				TunnelConfig:   &wg.Config{LocalPrivateKey: priv, PresharedKey: tc.config},
			}
			data, err := json.Marshal(reply)
			require.NoError(t, err)
			var want bytes.Buffer
			require.NoError(t, proto.Write(&want, "ok", string(data)+"\n"))

			var logs bytes.Buffer
			conn := &replyConn{}
			s := session{conn: conn, logger: log.New(&logs, "", 0)}
			require.True(t, s.marshal(reply))
			require.True(t, bytes.Equal(conn.wire.Bytes(), want.Bytes()), "client reply changed")
			require.Equal(t, tc.wantPSKs, bytes.Count(conn.wire.Bytes(), []byte(psk)))
			require.Equal(t, 2, bytes.Count(conn.wire.Bytes(), []byte(private)))
			require.True(t, bytes.Contains(logs.Bytes(), []byte("test-org")), "missing reply log")
			if bytes.Contains(logs.Bytes(), []byte(private)) {
				t.Error("private key in reply log")
			}
			if n := bytes.Count(logs.Bytes(), []byte(psk)); n != 0 {
				t.Errorf("preshared key appears %d times in reply log", n)
			}
		})
	}
}
