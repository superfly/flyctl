package apptemplate

import (
	"context"
	"io"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/prompt"
)

func TestFillApp(t *testing.T) {
	v := NewValues("kuma-test-abcd")
	got, err := v.Fill("${app.url}/setup on ${app.host} as ${app.name}")
	require.NoError(t, err)
	assert.Equal(t, "https://kuma-test-abcd.fly.dev/setup on kuma-test-abcd.fly.dev as kuma-test-abcd", got)
}

func TestFillRandomAndHex(t *testing.T) {
	v := NewValues("a")

	got, err := v.Fill("Ld1-${random:24}")
	require.NoError(t, err)
	assert.Regexp(t, `^Ld1-[A-Za-z0-9]{24}$`, got)

	got, err = v.Fill("${hex:32}")
	require.NoError(t, err)
	assert.Regexp(t, `^[0-9a-f]{64}$`, got)

	a, _ := v.Fill("${random:32}")
	b, _ := v.Fill("${random:32}")
	assert.NotEqual(t, a, b, "each ${random:N} is a new value")
}

func TestRandomStringUsesTheWholeAlphabet(t *testing.T) {
	s := RandomString(5000)
	for _, class := range []string{`[A-Z]`, `[a-z]`, `[0-9]`} {
		assert.Regexp(t, regexp.MustCompile(class), s)
	}
	assert.Len(t, s, 5000)
	assert.Regexp(t, `^[A-Za-z0-9]+$`, s)
}

func TestFillPostgres(t *testing.T) {
	v := NewValues("a")
	require.NoError(t, v.SetPostgres("postgresql://fly-user:s3cret@pgbouncer.abc123.flympg.net/fly-db"))

	assert.Equal(t, "direct.abc123.flympg.net", v.Service["postgres.host"])
	assert.Equal(t, "5432", v.Service["postgres.port"])
	assert.Equal(t, "fly-user", v.Service["postgres.user"])
	assert.Equal(t, "s3cret", v.Service["postgres.password"])
	assert.Equal(t, "fly-db", v.Service["postgres.database"])
	assert.Equal(t, "postgresql://fly-user:s3cret@direct.abc123.flympg.net/fly-db", v.Service["postgres.url"])

	got, err := v.Fill("${postgres.user}@${postgres.host}:${postgres.port}/${postgres.database}")
	require.NoError(t, err)
	assert.Equal(t, "fly-user@direct.abc123.flympg.net:5432/fly-db", got)
}

func TestFillRedisAndStorage(t *testing.T) {
	v := NewValues("a")
	require.NoError(t, v.SetRedis("\nYour database a-redis is ready. Apps in the personal org can connect to Redis at \x1b[32mredis://default:pw@fly-a-redis.upstash.io:6379\x1b[0m\n"))
	assert.Equal(t, "redis://default:pw@fly-a-redis.upstash.io:6379", v.Service["redis.url"])

	out := "Setting the following secrets on a:\nAWS_ACCESS_KEY_ID: tid_x\nAWS_ENDPOINT_URL_S3: https://fly.storage.tigris.dev\nAWS_REGION: auto\nAWS_SECRET_ACCESS_KEY: tsec_y\nBUCKET_NAME: a-files\n"
	require.NoError(t, v.SetStorage(out))
	got, err := v.Fill("${storage.bucket} ${storage.endpoint} ${storage.region} ${storage.access_key_id} ${storage.secret_access_key}")
	require.NoError(t, err)
	assert.Equal(t, "a-files https://fly.storage.tigris.dev auto tid_x tsec_y", got)

	assert.Error(t, NewValues("a").SetStorage("nothing"))
	assert.Error(t, NewValues("a").SetRedis("nothing"))
}

func TestFillServiceWithoutValue(t *testing.T) {
	_, err := NewValues("a").Fill("${postgres.url}")
	assert.ErrorContains(t, err, "didn't create postgres")
}

func TestFillLeavesSecretsPlaceholder(t *testing.T) {
	got, err := NewValues("a").Fill("${secrets.PASSWORD}")
	require.NoError(t, err)
	assert.Equal(t, "${secrets.PASSWORD}", got)

	name, ok := SecretCopy("${secrets.PASSWORD}")
	assert.True(t, ok)
	assert.Equal(t, "PASSWORD", name)
	_, ok = SecretCopy("pw ${secrets.PASSWORD}")
	assert.False(t, ok)
}

func TestFillStep(t *testing.T) {
	v := NewValues("a")
	v.OrgSlug = "acme"
	shown := map[string]string{"TOKEN": "abc123", "PHRASE": "two words"}

	for value, want := range map[string]string{
		"fly sprites proxy -o ${org.slug} -s ${app.name}":   "fly sprites proxy -o acme -s a",
		"curl '${app.url}/?t=${secrets.TOKEN}' ${inputs.X}": "curl 'https://a.fly.dev/?t=abc123' <X>",
		"login -p ${inputs.PHRASE}":                         "login -p <PHRASE>",
	} {
		assert.Equal(t, want, v.FillStep(value, shown, true))
	}
	assert.Equal(t, "Your phrase is two words.", v.FillStep("Your phrase is ${secrets.PHRASE}.", shown, false))
}

func TestSecretsWithLineBreaks(t *testing.T) {
	l := &launch{t: &Template{Secrets: []Pair{{Name: "PEM", Value: "first\nsecond\n"}}}, values: NewValues("a")}
	got, err := l.secrets()
	require.NoError(t, err)
	assert.Equal(t, "first\nsecond\n", got["PEM"])

	l.t.Secrets[0].Value = "first\r\nsecond"
	_, err = l.secrets()
	assert.ErrorContains(t, err, "[secrets] PEM: the value can't hold a carriage return")
}

func inputsTemplate(t *testing.T) *Template {
	tmpl, err := Load(writeTemplate(t, "example", nil))
	require.NoError(t, err)
	return tmpl
}

func TestCollectInputs(t *testing.T) {
	tmpl := inputsTemplate(t)

	values, err := CollectInputs(context.Background(), tmpl, map[string]string{"ADMIN_EMAIL": "me@example.com"}, false, io.Discard)
	require.NoError(t, err)
	require.Len(t, values, 3)
	assert.Equal(t, "me@example.com", values[0].Value)
	assert.Regexp(t, `^[A-Za-z0-9]{24}$`, values[1].Value)
	assert.True(t, values[1].Generated)
	assert.Equal(t, "https://one.example", values[2].Value)
	assert.False(t, values[2].Generated)
}

func TestCollectInputsRefuses(t *testing.T) {
	tmpl := inputsTemplate(t)
	cases := map[string]struct {
		given map[string]string
		want  string
	}{
		"required missing": {map[string]string{}, "input ADMIN_EMAIL (Admin email) is required: pass --input ADMIN_EMAIL=value"},
		"required empty":   {map[string]string{"ADMIN_EMAIL": ""}, "ADMIN_EMAIL (Admin email): required"},
		"not an email":     {map[string]string{"ADMIN_EMAIL": "me"}, "isn't an email address"},
		"too long":         {map[string]string{"ADMIN_EMAIL": "me@example.com", "ADMIN_PASSWORD": string(make([]byte, 73))}, "73 bytes; use at most 72"},
		"not an option":    {map[string]string{"ADMIN_EMAIL": "me@example.com", "PROVIDER": "https://x.example"}, "isn't one of"},
		"line break":       {map[string]string{"ADMIN_EMAIL": "me@example.com", "ADMIN_PASSWORD": "a\nb"}, "line break"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := CollectInputs(context.Background(), tmpl, tc.given, false, io.Discard)
			assert.ErrorContains(t, err, tc.want)
			assert.Equal(t, name == "required missing", prompt.IsNonInteractive(err))
		})
	}
}

func TestParseInputFlags(t *testing.T) {
	tmpl := inputsTemplate(t)

	given, err := ParseInputFlags(tmpl, []string{"ADMIN_EMAIL=me@example.com", "PROVIDER=https://two.example"})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"ADMIN_EMAIL": "me@example.com", "PROVIDER": "https://two.example"}, given)

	_, err = ParseInputFlags(tmpl, []string{"NOPE=1"})
	assert.ErrorContains(t, err, "the template's inputs are ADMIN_EMAIL, ADMIN_PASSWORD, PROVIDER")
	_, err = ParseInputFlags(tmpl, []string{"ADMIN_EMAIL"})
	assert.ErrorContains(t, err, "use NAME=value")
}
