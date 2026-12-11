package server

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/agent/internal/proto"
)

// Ensure enhanced commands opt into structured errors while legacy commands retain their exact wire reply.
func TestDiagnosticErrorNegotiation(t *testing.T) {
	for _, verb := range []string{"establish", "establish-diagnostics"} {
		t.Run(verb, func(t *testing.T) {
			server, client := net.Pipe()
			t.Cleanup(func() { _ = server.Close(); _ = client.Close() })
			s := &session{conn: server, logger: log.New(io.Discard, "", 0)}
			go s.runCommand(t.Context())
			require.NoError(t, proto.Write(client, verb))
			response, err := proto.Read(client)
			require.NoError(t, err)
			if verb == "establish" {
				require.Equal(t, "err "+errMalformedEstablish.Error(), string(response))
				return
			}
			require.True(t, bytes.HasPrefix(response, []byte("err ")))
			var detail map[string]any
			require.NoError(t, json.Unmarshal(response[len("err "):], &detail))
			require.Equal(t, errMalformedEstablish.Error(), detail["message"])
			require.Equal(t, "tunnel_establish", detail["operation"])
			require.Equal(t, "other", detail["reason"])
		})
	}
}
