package apptemplate

import (
	"context"
	"crypto"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

func fillKey(t *testing.T, value string) string {
	t.Helper()
	got, err := new(keys).fill(value)
	require.NoError(t, err)
	return got
}

func assertSigns(t *testing.T, key *rsa.PrivateKey) {
	t.Helper()
	require.NoError(t, key.Validate())
	digest := sha256.Sum256([]byte("message"))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	require.NoError(t, err)
	assert.NoError(t, rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], sig))
}

func TestKeyRSAPEM(t *testing.T) {
	for bits, size := range rsaBits {
		t.Run(bits, func(t *testing.T) {
			got := fillKey(t, "${rsa_pem:"+bits+"}")
			assert.Regexp(t, `^-----BEGIN PRIVATE KEY-----\n([A-Za-z0-9+/]{64}\n)+([A-Za-z0-9+/=]{1,64}\n)?-----END PRIVATE KEY-----\n$`, got)

			block, rest := pem.Decode([]byte(got))
			require.NotNil(t, block)
			assert.Empty(t, rest)
			parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
			require.NoError(t, err)
			key := parsed.(*rsa.PrivateKey)
			assert.Equal(t, size, key.N.BitLen())
			assert.Equal(t, 65537, key.E)
			assertSigns(t, key)
		})
	}
}

func TestKeyRSAJWKS(t *testing.T) {
	for bits, size := range rsaBits {
		t.Run(bits, func(t *testing.T) {
			got := fillKey(t, "${rsa_jwks:"+bits+"}")
			assert.NotContains(t, got, "\n")

			var set map[string][]map[string]string
			require.NoError(t, json.Unmarshal([]byte(got), &set))
			require.Len(t, set, 1)
			require.Len(t, set["keys"], 1)
			k := set["keys"][0]
			assert.Len(t, k, 12)
			assert.Equal(t, []string{"RSA", "sig", "RS256"}, []string{k["kty"], k["use"], k["alg"]})
			assert.Regexp(t, `^[0-9a-f]{16}$`, k["kid"])

			num := func(name string) *big.Int {
				b, err := base64.RawURLEncoding.DecodeString(k[name])
				require.NoError(t, err, name)
				require.NotEmpty(t, b, name)
				return new(big.Int).SetBytes(b)
			}
			key := &rsa.PrivateKey{
				PublicKey: rsa.PublicKey{N: num("n"), E: int(num("e").Int64())},
				D:         num("d"),
				Primes:    []*big.Int{num("p"), num("q")},
			}
			key.Precompute()
			assert.Equal(t, size, key.N.BitLen())
			assert.Equal(t, 65537, key.E)
			assert.Zero(t, key.Precomputed.Dp.Cmp(num("dp")))
			assert.Zero(t, key.Precomputed.Dq.Cmp(num("dq")))
			assert.Zero(t, key.Precomputed.Qinv.Cmp(num("qi")))
			assertSigns(t, key)
		})
	}
}

func TestKeyVAPID(t *testing.T) {
	var made keys
	private, err := made.fill("${vapid.private_key}")
	require.NoError(t, err)
	public, err := made.fill("${vapid.public_key}")
	require.NoError(t, err)
	assert.Regexp(t, `^[A-Za-z0-9_-]{43}$`, private)
	assert.Regexp(t, `^B[A-Za-z0-9_-]{86}$`, public)

	scalar, err := base64.RawURLEncoding.DecodeString(private)
	require.NoError(t, err)
	key, err := ecdh.P256().NewPrivateKey(scalar)
	require.NoError(t, err)
	assert.Equal(t, public, base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()))
}

func TestKeysDiffer(t *testing.T) {
	for _, value := range []string{"${rsa_pem:2048}", "${rsa_jwks:2048}", "${vapid.private_key}", "${vapid.public_key}"} {
		assert.NotEqual(t, fillKey(t, value), fillKey(t, value), value)

		_, err := NewValues("a").Fill(value)
		assert.ErrorContains(t, err, "goes only in [secrets]")
	}
	_, err := new(keys).fill("${rsa_pem:1024}")
	assert.ErrorContains(t, err, "isn't a key")
}

const keySecrets = `[secrets]
PEM = "${rsa_pem:2048}"
JWKS = "${rsa_jwks:2048}"
VAPID_PRIVATE = "${vapid.private_key}"
VAPID_PUBLIC = "${vapid.public_key}"
TOKEN = "apiv3_${random:64}"

[secret_files]
TOKEN_FILE = '{"token":"${secrets.TOKEN}","name":"_admin"}'
`

func keySpec() string {
	spec := strings.Replace(goodSpec, "postgres = \"dev-256\"\n", "", 1)
	spec = strings.Replace(spec, "DB_HOST = \"${postgres.host}\"\n", "", 1)
	spec = strings.Replace(spec, "[secrets]\nKEY = \"${random:32}\"\nDATABASE_URL = \"${postgres.url}\"\n", keySecrets, 1)
	return strings.Replace(spec, "[targets]\n", `[[steps]]
title = "Copy your token"
copy = "${secrets.TOKEN}"

[[steps]]
title = "Read your signing key"
copy = "${secrets.PEM}"

[targets]
`, 1)
}

func TestLoadKeys(t *testing.T) {
	tmpl, err := Load(writeTemplate(t, "example", map[string]string{TemplateFile: keySpec()}))
	require.NoError(t, err)
	assert.Len(t, tmpl.Secrets, 5)
	assert.Equal(t, []Pair{{Name: "TOKEN_FILE", Value: `{"token":"${secrets.TOKEN}","name":"_admin"}`}}, tmpl.SecretFiles)
}

func TestLoadRefusesKeys(t *testing.T) {
	file := `'{"token":"${secrets.TOKEN}","name":"_admin"}'`
	cases := []struct{ name, old, new, want string }{
		{"size not in the list", "${rsa_pem:2048}", "${rsa_pem:1024}", "${rsa_pem:1024} isn't a placeholder"},
		{"size between two", "${rsa_jwks:2048}", "${rsa_jwks:2049}", "${rsa_jwks:2049} isn't a placeholder"},
		{"no size", "${rsa_pem:2048}", "${rsa_pem}", "${rsa_pem} isn't a placeholder"},
		{"unknown vapid part", "${vapid.private_key}", "${vapid.key}", "${vapid.key} isn't a placeholder"},
		{"text around a key", "${rsa_pem:2048}", "x ${rsa_pem:2048}", "${rsa_pem:2048} must be the whole value"},
		{"two keys in one value", "${rsa_pem:2048}", "${rsa_pem:2048}${rsa_pem:2048}", "${rsa_pem:2048} must be the whole value"},
		{"half a vapid pair", "VAPID_PUBLIC = \"${vapid.public_key}\"\n", "", "[secrets]: ${vapid.private_key} and ${vapid.public_key} go together"},
		{"key in [env]", `URL = "${app.url}"`, `URL = "${rsa_pem:2048}"`, "[env] URL: ${rsa_pem:2048} goes only in [secrets]"},
		{"public key in [env]", `URL = "${app.url}"`, `URL = "${vapid.public_key}"`, "[env] URL: ${vapid.public_key} goes only in [secrets]"},
		{"key as a default", `default = "${random:24}"`, `default = "${rsa_jwks:2048}"`, "default: ${rsa_jwks:2048} goes only in [secrets]"},
		{"key in a step's text", `title = "Read your signing key"`, "title = \"Read your signing key\"\ntext = \"${secrets.PEM}\"", "text: ${secrets.PEM} is a key"},
		{"key in a longer copy", `"${secrets.PEM}"`, `"echo ${secrets.PEM}"`, "copy: ${secrets.PEM} is a key"},
		{"key in a link", "${app.url}/login", "${app.url}/${secrets.PEM}", "link: ${secrets.PEM} goes only in a step's copy or text"},
		{"key placeholder in a step", `"${secrets.PEM}"`, `"${rsa_pem:2048}"`, "copy: ${rsa_pem:2048} goes only in [secrets]"},
		{"step names a file", `"${secrets.PEM}"`, `"${secrets.TOKEN_FILE}"`, "${secrets.TOKEN_FILE} is neither a secret nor an input"},
		{"key in a file", file, `"${secrets.PEM}"`, "[secret_files] TOKEN_FILE: ${secrets.PEM} holds ${rsa_pem:2048}"},
		{"key placeholder in a file", file, `"${rsa_pem:2048}"`, "[secret_files] TOKEN_FILE: a file is text and ${secrets.NAME}, not ${rsa_pem:2048}"},
		{"random in a file", file, `"${random:8}"`, "a file is text and ${secrets.NAME}, not ${random:8}"},
		{"input in a file", file, `"${secrets.ADMIN_EMAIL}"`, "${secrets.ADMIN_EMAIL} isn't in [secrets]"},
		{"app in a secret in a file", `"apiv3_${random:64}"`, `"${app.name}-${random:64}"`, "${secrets.TOKEN} holds ${app.name}"},
		{"unclosed in a file", file, `"${secrets.TOKEN"`, "[secret_files] TOKEN_FILE: an unclosed ${"},
		{"file named as a secret", "TOKEN_FILE =", "TOKEN =", "[secret_files] TOKEN: [secrets] TOKEN has the same name"},
		{"file named as an env value", "TOKEN_FILE =", "URL =", "[env] URL: [secret_files] URL has the same name"},
		{"file named as an input", "TOKEN_FILE =", "PROVIDER =", "[inputs.PROVIDER]: [secret_files] PROVIDER has the same name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := keySpec()
			require.Contains(t, spec, tc.old)
			_, err := Load(writeTemplate(t, "example", map[string]string{TemplateFile: strings.Replace(spec, tc.old, tc.new, 1)}))
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

func noBillingCheck(context.Context, *uiex.Organization, bool) error { return nil }

func fakeLaunch(t *testing.T, root, target, failOn string) (printed, input string, err error) {
	t.Helper()
	spec := keySpec()
	if target == "sprite" {
		spec = spriteSpec(spec)
	}

	return fakeLaunchSpec(t, root, target, failOn, spec, noBillingCheck)
}

func spriteSpec(spec string) string {
	return strings.Replace(spec, "[[steps]]\ntitle = \"Copy your token\"\ncopy = \"${secrets.TOKEN}\"\n\n[[steps]]\ntitle = \"Read your signing key\"\ncopy = \"${secrets.PEM}\"\n\n", "", 1)
}

func fakeLaunchSpec(t *testing.T, root, target, failOn, spec string, checkBilling func(context.Context, *uiex.Organization, bool) error) (printed, input string, err error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake fly is a shell script")
	}
	fake := t.TempDir()
	stdin := filepath.Join(fake, "stdin")
	script := fmt.Sprintf(`#!/bin/sh
echo "$@" >> '%[1]s/args'
case "$1 $2" in
"secrets import" | "sprites exec") cat > '%[2]s' ;;
"sprites url") echo '{"url":"https://example.sprites.app"}' ;;
"sprites list") cat '%[1]s/sprites' 2>/dev/null ;;
"mpg create") echo '{"id":"cluster1"}' ;;
"mpg attach") printf '\nPostgres cluster cluster1 is being attached to example-abcd\nThe following secret was added to example-abcd:\n  DATABASE_URL=postgresql://fly-user:pgsecret123@pgbouncer.abc.flympg.net/fly-db\n' ;;
"storage create") printf 'Setting the following secrets on example-abcd:\nAWS_ACCESS_KEY_ID: tid_key123\nAWS_ENDPOINT_URL_S3: https://fly.storage.tigris.dev\nAWS_REGION: auto\nAWS_SECRET_ACCESS_KEY: tsec_secret123\nBUCKET_NAME: example-abcd-files\n' ;;
esac
if [ "$1 $2" = '%[3]s' ]; then echo "refused" >&2; exit 1; fi
exit 0
`, root, stdin, failOn)
	require.NoError(t, os.WriteFile(filepath.Join(fake, "fly"), []byte(script), 0o755))

	savedExecutable, savedLookup := executable, lookupApp
	t.Cleanup(func() { executable, lookupApp = savedExecutable, savedLookup })
	executable = func() (string, error) { return filepath.Join(fake, "fly"), nil }
	created := false
	lookupApp = func(context.Context, string) (*appIdentity, error) {
		if !created {
			if args, _ := os.ReadFile(filepath.Join(root, "args")); strings.Contains(string(args), "apps create") {
				created = true
			}
			if !created {
				return nil, nil
			}
		}

		return &appIdentity{ID: 42, Org: "acme"}, nil
	}

	require.NoError(t, os.Mkdir(filepath.Join(root, "tmp"), 0o700))
	t.Setenv("TMPDIR", filepath.Join(root, "tmp"))
	t.Setenv("LOG_LEVEL", "debug")

	sprite := "\n[targets.sprite]\nwhy = \"For one person.\"\nsetup = \"sprite/setup.sh\"\n"
	if strings.Contains(spec, "[targets.sprite]") {
		sprite = ""
	}
	dir := writeTemplate(t, "example", map[string]string{
		TemplateFile:      spec + sprite,
		"sprite/setup.sh": "#!/bin/sh\necho ready\n",
	})
	flags := pflag.NewFlagSet("launch", pflag.ContinueOnError)
	flags.String("name", "example-abcd", "")
	flags.String("target", target, "")
	flags.String("region", "iad", "")
	flags.Bool("yes", true, "")
	flags.StringArray("input", []string{"ADMIN_EMAIL=o'brien@example.com"}, "")

	ios, _, out, errOut := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), ios)
	ctx = flagctx.NewContext(ctx, flags)
	ctx = config.NewContext(ctx, &config.Config{Organization: "acme"})
	ctx = state.WithConfigDirectory(ctx, filepath.Join(root, "config"))
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		GetRegionsFunc: func(context.Context) (*flaps.RegionData, error) {
			return &flaps.RegionData{Regions: []fly.Region{{Code: "iad"}}}, nil
		},
	})
	ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
		ListOrganizationsFunc: func(context.Context, bool) ([]uiex.Organization, error) {
			return []uiex.Organization{{Slug: "acme", Name: "Acme"}}, nil
		},
	})

	err = Launch(ctx, dir, checkBilling)

	data, _ := os.ReadFile(stdin)

	return out.String() + errOut.String() + fmt.Sprint(err), string(data), err
}

func launchKeys(t *testing.T, root, failOn string) (printed string, secrets map[string]string, err error) {
	t.Helper()
	printed, input, err := fakeLaunch(t, root, "machine", failOn)
	secrets = map[string]string{}
	for _, m := range regexp.MustCompile(`(?ms)^([A-Z_]+)="""(.*?)"""$`).FindAllStringSubmatch(input, -1) {
		secrets[m[1]] = m[2]
	}

	return printed, secrets, err
}

func keyParts(t *testing.T, secrets map[string]string) []string {
	t.Helper()
	parts := []string{secrets["VAPID_PRIVATE"], secrets["VAPID_PUBLIC"], secrets["TOKEN_FILE"], "PRIVATE KEY"}
	lines := strings.Split(strings.TrimSpace(secrets["PEM"]), "\n")
	parts = append(parts, lines[1:len(lines)-1]...)

	var set map[string][]map[string]string
	require.NoError(t, json.Unmarshal([]byte(secrets["JWKS"]), &set))
	for _, name := range []string{"n", "d", "p", "q", "dp", "dq", "qi"} {
		parts = append(parts, set["keys"][0][name])
	}
	for _, p := range parts {
		require.Greater(t, len(p), 8)
	}

	return parts
}

func assertNoKey(t *testing.T, root, printed string, secrets map[string]string) {
	t.Helper()
	parts := keyParts(t, secrets)
	for _, p := range parts {
		assert.NotContains(t, printed, p)
	}
	var seen []string
	require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		seen = append(seen, d.Name())
		for _, p := range parts {
			assert.NotContains(t, string(data), p, path)
		}
		assert.NotContains(t, string(data), secrets["TOKEN"], path)

		return nil
	}))
	assert.Subset(t, seen, []string{"args", ConfigFile, "example-abcd.json"})
}

func TestLaunchNeverShowsAKey(t *testing.T) {
	root := t.TempDir()
	printed, secrets, err := launchKeys(t, root, "")
	require.NoError(t, err)

	block, _ := pem.Decode([]byte(secrets["PEM"]))
	require.NotNil(t, block)
	_, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	require.NoError(t, err)
	file, err := base64.StdEncoding.DecodeString(secrets["TOKEN_FILE"])
	require.NoError(t, err)
	assert.JSONEq(t, `{"token":"`+secrets["TOKEN"]+`","name":"_admin"}`, string(file))
	assert.Regexp(t, `^apiv3_[A-Za-z0-9]{64}$`, secrets["TOKEN"])

	assert.Equal(t, 1, strings.Count(printed, secrets["TOKEN"]))
	assert.Contains(t, printed, `$ fly ssh console -a example-abcd -C "printenv PEM"`)
	assertNoKey(t, root, printed, secrets)
}

func TestFailedLaunchNeverShowsAKey(t *testing.T) {
	for _, failOn := range []string{"secrets import", "deploy -a"} {
		t.Run(failOn, func(t *testing.T) {
			root := t.TempDir()
			printed, secrets, err := launchKeys(t, root, failOn)
			require.Error(t, err)
			assert.Contains(t, printed, "The launch stopped")
			assert.NotContains(t, printed, secrets["TOKEN"])
			assertNoKey(t, root, printed, secrets)
		})
	}
}

func TestSpriteInputsStayOffTheCommandLine(t *testing.T) {
	root := t.TempDir()
	printed, input, err := fakeLaunch(t, root, "sprite", "")
	require.NoError(t, err)

	password := regexp.MustCompile(`(?m)^export ADMIN_PASSWORD='([A-Za-z0-9]{24})'$`).FindStringSubmatch(input)
	require.NotNil(t, password)
	assert.Contains(t, input, "export PUBLIC_URL='https://example.sprites.app'\n")
	assert.Contains(t, input, `export ADMIN_EMAIL='o'\''brien@example.com'`+"\n")

	args, err := os.ReadFile(filepath.Join(root, "args"))
	require.NoError(t, err)
	assert.Contains(t, string(args), "sprites exec -o acme -s example-abcd -- bash\n")
	for _, value := range []string{"brien@example.com", password[1], "https://one.example"} {
		assert.NotContains(t, string(args), value)
	}
	assert.NotContains(t, printed, "brien@example.com")
	assert.Equal(t, 1, strings.Count(printed, password[1]))
}

func TestSpriteSetupRuns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a Sprite's setup runs in bash on Linux")
	}
	home := t.TempDir()
	value := `it's "$(id)" \ $HOME`
	inputs := []InputValue{{Input: Input{Name: "NOTE"}, Value: value}}
	cmd := exec.Command("bash")
	cmd.Env = append(os.Environ(), "HOME="+home)
	cmd.Stdin = strings.NewReader(spriteSetup("#!/bin/bash\nprintf '%s|%s' \"$PUBLIC_URL\" \"$NOTE\"\nexit 7\n\n", "https://a.example", inputs))
	out, err := cmd.Output()

	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	assert.Equal(t, 7, exit.ExitCode())
	assert.Equal(t, "https://a.example|"+value, string(out))
	saved, err := os.ReadFile(filepath.Join(home, "setup.sh"))
	require.NoError(t, err)
	assert.NotContains(t, string(saved), value)
}
