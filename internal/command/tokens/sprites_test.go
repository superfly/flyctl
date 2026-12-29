package tokens

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	flytokens "github.com/superfly/fly-go/tokens"

	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/iostreams"
)

const (
	rootSpritesToken     = "fm2_root"
	narrowedSpritesToken = "fm2_narrowed"
)

// fakeSpritesTokens is the Sprites API's token endpoints.
type fakeSpritesTokens struct {
	t *testing.T
	*httptest.Server

	mu       sync.Mutex
	requests []string
	bodies   map[string]map[string]any

	// mintToken is what a mint returns; attenuateStatus fails attenuation.
	mintToken       string
	attenuateStatus int
}

func newFakeSpritesTokens(t *testing.T) *fakeSpritesTokens {
	t.Helper()

	f := &fakeSpritesTokens{t: t, bodies: map[string]map[string]any{}, mintToken: rootSpritesToken}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	t.Setenv("SPRITES_API_URL", f.URL)
	t.Setenv("SPRITE_URL", "")

	return f
}

func (f *fakeSpritesTokens) serve(w http.ResponseWriter, r *http.Request) {
	key := r.Method + " " + r.URL.Path
	body, _ := io.ReadAll(r.Body)

	f.mu.Lock()
	f.requests = append(f.requests, key)
	if len(body) > 0 {
		var parsed map[string]any
		require.NoError(f.t, json.Unmarshal(body, &parsed))
		f.bodies[key] = parsed
	}
	f.mu.Unlock()

	auth := r.Header.Get("Authorization")
	require.Equal(f.t, buildinfo.UserAgent(), r.Header.Get("User-Agent"), key)

	switch key {
	case "POST /v1/organizations/my-org/tokens":
		require.True(f.t, strings.HasPrefix(auth, "FlyV1 fm2_"), auth)
		w.WriteHeader(http.StatusCreated)
		require.NoError(f.t, json.NewEncoder(w).Encode(map[string]string{"token": f.mintToken}))
	case "DELETE /v1/organizations/my-org/tokens":
		require.True(f.t, strings.HasPrefix(auth, "FlyV1 fm2_"), auth)
		w.WriteHeader(http.StatusNoContent)
	case "POST /v1/tokens/attenuate":
		require.True(f.t, strings.HasPrefix(auth, "Bearer fm2_"), auth)
		if f.attenuateStatus != 0 {
			w.WriteHeader(f.attenuateStatus)
			require.NoError(f.t, json.NewEncoder(w).Encode(map[string]string{"error": `unknown sprite "nope"`}))
			return
		}
		require.NoError(f.t, json.NewEncoder(w).Encode(map[string]string{"token": narrowedSpritesToken}))
	case "GET /v1/tokens/self":
		require.Equal(f.t, "Bearer "+narrowedSpritesToken, auth)
		w.Write([]byte(`{"id":"abc","format":"macaroon","expires_at":"2030-01-02T03:04:05Z",` + //nolint:errcheck
			`"caveats":[{"type":"SpritesOrganization","body":{"id":1}},{"type":"TokenMint","body":{"max_ttl":0}}]}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeSpritesTokens) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.requests...)
}

func (f *fakeSpritesTokens) body(key string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.bodies[key]
}

type tokenRun struct {
	out, errOut string
	err         error
}

func runTokenCommand(t *testing.T, cmd *cobra.Command, run func(context.Context) error, jsonOut bool, flyToken string, args ...string) tokenRun {
	t.Helper()

	require.NoError(t, cmd.ParseFlags(args))
	ios, _, out, errOut := iostreams.Test()
	ctx := iostreams.NewContext(flag.NewContext(t.Context(), cmd.Flags()), ios)
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: jsonOut, Tokens: flytokens.Parse(flyToken)})

	err := run(ctx)

	return tokenRun{out: out.String(), errOut: errOut.String(), err: err}
}

func TestCreateSpritesTokenNarrowed(t *testing.T) {
	api := newFakeSpritesTokens(t)

	res := runTokenCommand(t, newSprites(), runCreateSprites, false, permissionToken(t),
		"--org", "my-org", "--name", "CI", "--sprite", "web", "--sprite", "db=read,exec",
		"--sprite", "db=exec,fs", "--label", "ci", "--label", "x", "--name-prefix", "ci-",
		"--max-sprites", "0", "--read-only", "--expiry", "90m")
	require.NoError(t, res.err)

	require.Equal(t, narrowedSpritesToken+"\n", res.out)
	require.Contains(t, res.errOut, `Created Sprites token "CI" in organization my-org`)
	require.Contains(t, res.errOut, "Sprite: db (read,exec,fs)")
	require.Contains(t, res.errOut, "Sprite: web (all actions)")
	require.Contains(t, res.errOut, "Privileges: read-only")
	require.NotContains(t, res.errOut, "fm2_")

	require.Equal(t, []string{"POST /v1/organizations/my-org/tokens", "POST /v1/tokens/attenuate"}, api.seen())
	require.Equal(t, map[string]any{"description": "CI"}, api.body("POST /v1/organizations/my-org/tokens"))

	all := make([]any, len(spriteActions))
	for i, a := range spriteActions {
		all[i] = a
	}
	require.Equal(t, map[string]any{
		"ttl":         float64(5400),
		"sprites":     map[string]any{"web": all, "db": []any{"read", "exec", "fs"}},
		"privileges":  []any{},
		"labels":      []any{"ci", "x"},
		"name_prefix": "ci-",
		"max_sprites": float64(0),
	}, api.body("POST /v1/tokens/attenuate"))
}

func TestCreateSpritesTokenUnrestricted(t *testing.T) {
	api := newFakeSpritesTokens(t)

	res := runTokenCommand(t, newSprites(), runCreateSprites, false, permissionToken(t), "--org", "my-org")
	require.NoError(t, res.err)

	require.Equal(t, rootSpritesToken+"\n", res.out)
	require.Contains(t, res.errOut, "everything in the organization")
	require.Equal(t, []string{"POST /v1/organizations/my-org/tokens"}, api.seen())
	require.Equal(t, map[string]any{"description": "flyctl Sprites token"}, api.body("POST /v1/organizations/my-org/tokens"))
}

func TestCreateSpritesTokenJSON(t *testing.T) {
	api := newFakeSpritesTokens(t)

	res := runTokenCommand(t, newSprites(), runCreateSprites, true, permissionToken(t),
		"--org", "my-org", "--privilege", "usage.read")
	require.NoError(t, res.err)
	require.Empty(t, res.errOut)

	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(res.out), &got))
	require.Equal(t, map[string]any{
		"token":      narrowedSpritesToken,
		"expires_at": "2030-01-02T03:04:05Z",
		"caveats": []any{
			map[string]any{"type": "SpritesOrganization", "body": map[string]any{"id": float64(1)}},
			map[string]any{"type": "TokenMint", "body": map[string]any{"max_ttl": float64(0)}},
		},
	}, got)

	require.Equal(t, map[string]any{"privileges": []any{"usage.read"}}, api.body("POST /v1/tokens/attenuate"))
	require.Equal(t, []string{"POST /v1/organizations/my-org/tokens", "POST /v1/tokens/attenuate", "GET /v1/tokens/self"}, api.seen())
}

func TestCreateSpritesTokenRevokesRootWhenNarrowingFails(t *testing.T) {
	api := newFakeSpritesTokens(t)
	api.attenuateStatus = http.StatusBadRequest

	res := runTokenCommand(t, newSprites(), runCreateSprites, false, permissionToken(t),
		"--org", "my-org", "--sprite", "nope")
	require.ErrorContains(t, res.err, `unknown sprite "nope" (status 400)`)
	require.Empty(t, res.out)

	require.Equal(t, []string{
		"POST /v1/organizations/my-org/tokens",
		"POST /v1/tokens/attenuate",
		"DELETE /v1/organizations/my-org/tokens",
	}, api.seen())
	require.Equal(t, map[string]any{"token": rootSpritesToken}, api.body("DELETE /v1/organizations/my-org/tokens"))
}

func TestCreateSpritesTokenRefusesNarrowingOpaqueToken(t *testing.T) {
	api := newFakeSpritesTokens(t)
	api.mintToken = "my-org/1/2/secret"

	res := runTokenCommand(t, newSprites(), runCreateSprites, false, permissionToken(t),
		"--org", "my-org", "--read-only")
	require.ErrorContains(t, res.err, "organization my-org issues Sprites 1 tokens, which can't be narrowed")
	require.Empty(t, res.out)

	require.Equal(t, []string{"POST /v1/organizations/my-org/tokens", "DELETE /v1/organizations/my-org/tokens"}, api.seen())
	require.Equal(t, map[string]any{"token": "my-org/1/2/secret"}, api.body("DELETE /v1/organizations/my-org/tokens"))
}

func TestCreateSpritesTokenFlagErrors(t *testing.T) {
	for _, tc := range []struct {
		args []string
		err  string
	}{
		{[]string{"--read-only", "--privilege", "usage.read"}, "pass --read-only or --privilege, not both"},
		{[]string{"--sprite", "=read"}, `--sprite takes NAME or NAME=ACTION[,ACTION...], not "=read"`},
		{[]string{"--sprite", "web="}, `--sprite takes NAME or NAME=ACTION[,ACTION...], not "web="`},
		{[]string{"--max-sprites", "-1"}, "--max-sprites can't be negative"},
		{[]string{"--expiry", "500ms"}, "--expiry must be at least 1s"},
		{[]string{"--expiry", "9000h"}, "--expiry can be at most a year (8760h)"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			api := newFakeSpritesTokens(t)

			res := runTokenCommand(t, newSprites(), runCreateSprites, false, permissionToken(t),
				append([]string{"--org", "my-org"}, tc.args...)...)
			require.EqualError(t, res.err, tc.err)
			require.Empty(t, api.seen())
		})
	}
}

func TestAttenuateSpritesToken(t *testing.T) {
	api := newFakeSpritesTokens(t)
	t.Setenv("SPRITE_TOKEN", rootSpritesToken)

	res := runTokenCommand(t, newAttenuate(), runAttenuate, false, "",
		"--sprite", "web=read", "--expiry", "1500ms")
	require.NoError(t, res.err)

	require.Equal(t, narrowedSpritesToken+"\n", res.out)
	require.Contains(t, res.errOut, "Narrowed the Sprites token")
	require.Contains(t, res.errOut, "Sprite: web (read)")
	// The expiry is the narrowed token's own, as the API reports it.
	require.Contains(t, res.errOut, "Expires: 2030-01-02T03:04:05Z")
	require.Equal(t, []string{"POST /v1/tokens/attenuate", "GET /v1/tokens/self"}, api.seen())
	require.Equal(t, map[string]any{"ttl": float64(2), "sprites": map[string]any{"web": []any{"read"}}},
		api.body("POST /v1/tokens/attenuate"))
}

func TestAttenuateSpritesTokenFromAccessTokenFlag(t *testing.T) {
	api := newFakeSpritesTokens(t)
	t.Setenv("SPRITE_TOKEN", "")

	cmd := newAttenuate()
	cmd.Flags().String("access-token", "", "")

	res := runTokenCommand(t, cmd, runAttenuate, true, "", "--access-token", rootSpritesToken, "--read-only")
	require.NoError(t, res.err)

	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(res.out), &got))
	require.Equal(t, narrowedSpritesToken, got["token"])
	require.Len(t, got["caveats"], 2)
	require.Equal(t, map[string]any{"privileges": []any{}}, api.body("POST /v1/tokens/attenuate"))
}

// SPRITE_TOKEN wins over -t, as in fly sprites, but not silently: the token
// narrowed is not the one -t names.
func TestAttenuateSpritesTokenWarnsAccessTokenIgnored(t *testing.T) {
	api := newFakeSpritesTokens(t)
	t.Setenv("SPRITE_TOKEN", rootSpritesToken)

	cmd := newAttenuate()
	cmd.Flags().String("access-token", "", "")

	res := runTokenCommand(t, cmd, runAttenuate, false, "", "--access-token", "fm2_other", "--read-only")
	require.NoError(t, res.err)
	require.Equal(t, narrowedSpritesToken+"\n", res.out)
	require.Contains(t, res.errOut, "--access-token is ignored because SPRITE_TOKEN is set")
	require.Equal(t, []string{"POST /v1/tokens/attenuate", "GET /v1/tokens/self"}, api.seen())

	// The same token both ways is no conflict.
	cmd = newAttenuate()
	cmd.Flags().String("access-token", "", "")
	res = runTokenCommand(t, cmd, runAttenuate, false, "", "--access-token", rootSpritesToken, "--read-only")
	require.NoError(t, res.err)
	require.NotContains(t, res.errOut, "ignored")
}

func TestAttenuateSpritesTokenErrors(t *testing.T) {
	api := newFakeSpritesTokens(t)
	t.Setenv("SPRITE_TOKEN", "")

	res := runTokenCommand(t, newAttenuate(), runAttenuate, false, "", "--read-only")
	require.ErrorContains(t, res.err, "no Sprites token to narrow")

	t.Setenv("SPRITE_TOKEN", rootSpritesToken)
	res = runTokenCommand(t, newAttenuate(), runAttenuate, false, "", "--read-only", "--file", "caveats.json")
	require.ErrorContains(t, res.err, "--file takes Fly.io caveats")

	api.attenuateStatus = http.StatusBadRequest
	res = runTokenCommand(t, newAttenuate(), runAttenuate, false, "", "--sprite", "nope")
	require.ErrorContains(t, res.err, `failed narrowing the Sprites token: unknown sprite "nope" (status 400)`)
	require.Empty(t, res.out)

	require.Equal(t, []string{"POST /v1/tokens/attenuate"}, api.seen())
}
