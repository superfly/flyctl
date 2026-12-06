package tokens

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/macaroon"
	"github.com/superfly/macaroon/flyio"
	"github.com/superfly/macaroon/resset"
)

func writeCaveats(t *testing.T) string {
	t.Helper()

	data, err := json.Marshal(macaroon.NewCaveatSet(&flyio.Organization{ID: 42, Mask: resset.ActionRead}))
	require.NoError(t, err)

	path := filepath.Join(t.TempDir(), "caveats.json")
	require.NoError(t, os.WriteFile(path, data, 0o600))

	return path
}

// With --json, a Fly.io token comes out as {"token": ...}, like a Sprites
// token does, so scripts can read either the same way.
func TestAttenuateFlyTokenJSON(t *testing.T) {
	res := runTokenCommand(t, newAttenuate(), runAttenuate, true, permissionToken(t), "--json", "--file", writeCaveats(t))
	require.NoError(t, res.err)

	var got struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal([]byte(res.out), &got), res.out)
	require.True(t, strings.HasPrefix(got.Token, "FlyV1 fm2_"), got.Token)

	perms := decodePermission(t, got.Token)
	require.Len(t, perms, 1)
	require.Len(t, perms[0].UnsafeCaveats.Caveats, 2)
}

// FLY_JSON without --json leaves a Fly.io token bare, as it always has, so
// scripts that export FLY_JSON for other commands keep working.
func TestAttenuateFlyTokenBareWithFlyJSON(t *testing.T) {
	res := runTokenCommand(t, newAttenuate(), runAttenuate, true, permissionToken(t), "--file", writeCaveats(t))
	require.NoError(t, res.err)
	require.True(t, strings.HasPrefix(res.out, "FlyV1 fm2_"), res.out)
}
