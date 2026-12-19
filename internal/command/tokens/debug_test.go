package tokens

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	flytokens "github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/macaroon"
	"github.com/superfly/macaroon/flyio"
)

func TestDebugCheckStdin(t *testing.T) {
	single := permissionToken(t)
	segment := strings.TrimPrefix(single, "FlyV1 ")
	raw, err := macaroon.Parse(single)
	require.NoError(t, err)
	require.Len(t, raw, 1)

	// Keep the 116-character cut inside the first encoded macaroon.
	m, err := macaroon.New([]byte(strings.Repeat("test", 32)), flyio.LocationPermission, macaroon.NewSigningKey())
	require.NoError(t, err)
	long, err := m.Encode()
	require.NoError(t, err)
	require.Greater(t, len(macaroon.ToAuthorizationHeader(long)), 116)
	bundle := macaroon.ToAuthorizationHeader(long, raw[0])

	for _, tc := range []struct {
		name, input, wantError string
	}{
		{"single", single, ""},
		{"bundle", bundle, ""},
		{"surrounding whitespace", " \t" + single + "\n", ""},
		{"truncated at 116", bundle[:116], "segment 1"},
		{"truncated second", single + "," + segment[:20], "segment 2"},
		{"empty", "", "FlyV1"},
		{"missing header", segment, "FlyV1"},
		{"header only", "FlyV1 ", "FlyV1"},
		{"missing prefix", "FlyV1 " + strings.TrimPrefix(segment, "fm2_"), "segment 1"},
		{"empty payload", "FlyV1 fm2_", "segment 1"},
		{"empty first", "FlyV1 ," + segment, "segment 1"},
		{"empty middle", single + ",," + segment, "segment 2"},
		{"empty last", single + ",", "segment 2"},
		{"bad encoding", single + ",fm2_secret!", "segment 2"},
		{"undecodable", "FlyV1 fm2_AAAA", "segment 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newDebug()
			require.NoError(t, cmd.ParseFlags([]string{"--check-stdin"}))
			streams, in, out, errOut := iostreams.Test()
			in.WriteString(tc.input)
			ctx := iostreams.NewContext(flag.NewContext(t.Context(), cmd.Flags()), streams)
			ctx = config.NewContext(ctx, &config.Config{Tokens: flytokens.Parse(single)})

			err := runDebug(ctx)
			require.Empty(t, out.String())
			require.Empty(t, errOut.String())
			if tc.wantError == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantError)
			require.ErrorContains(t, err, "recopy the complete token")
			require.NotContains(t, err.Error(), "fm2_")
			require.NotContains(t, err.Error(), "secret")
			require.NotContains(t, err.Error(), segment[4:20])
		})
	}
}

func TestDebugWithoutCheckStdin(t *testing.T) {
	// The original inspection command prints JSON directly to stdout.
	out, err := os.CreateTemp(t.TempDir(), "debug")
	require.NoError(t, err)
	defer out.Close()
	original := os.Stdout
	defer func() { os.Stdout = original }()
	os.Stdout = out
	res := runTokenCommand(t, newDebug(), runDebug, false, permissionToken(t))
	require.NoError(t, res.err)
	_, err = out.Seek(0, 0)
	require.NoError(t, err)
	var macs []json.RawMessage
	require.NoError(t, json.NewDecoder(out).Decode(&macs))
	require.Len(t, macs, 1)
}
