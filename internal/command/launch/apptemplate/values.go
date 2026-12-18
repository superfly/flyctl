package apptemplate

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

type valueContext int

const (
	inSecrets valueContext = iota
	inEnv
	inDefault
	inStep
)

type placeholder struct {
	raw     string
	kind    string // random, hex, app, postgres, redis, storage, secrets
	arg     string
	secret  bool
	unknown bool
}

var placeholderPattern = regexp.MustCompile(`\$\{([^}]*)\}`)

var serviceParts = map[string]map[string]bool{
	"app":      {"name": false, "host": false, "url": false},
	"postgres": {"url": true, "host": false, "port": false, "user": false, "password": true, "database": false},
	"redis":    {"url": true},
	"storage":  {"bucket": false, "endpoint": false, "region": false, "access_key_id": true, "secret_access_key": true},
}

func parsePlaceholder(raw string) placeholder {
	inner := raw[2 : len(raw)-1]
	p := placeholder{raw: raw}

	for _, kind := range []string{"random", "hex"} {
		if n, ok := strings.CutPrefix(inner, kind+":"); ok {
			p.kind, p.arg, p.secret = kind, n, true
			if v, err := strconv.Atoi(n); err != nil || v < 1 || v > 999 || n != strconv.Itoa(v) {
				p.unknown = true
			}
			return p
		}
	}

	kind, arg, ok := strings.Cut(inner, ".")
	if !ok {
		p.unknown = true
		return p
	}
	p.kind, p.arg = kind, arg
	if kind == "secrets" {
		p.secret = true
		p.unknown = !namePattern.MatchString(arg)
		return p
	}
	secret, known := serviceParts[kind][arg]
	p.secret, p.unknown = secret, !known
	return p
}

func checkValue(c *checker, where, value string, ctx valueContext, t *Template) {
	if value == "" {
		return
	}
	if strings.Count(value, "${") != len(placeholderPattern.FindAllString(value, -1)) {
		c.add(where, "an unclosed ${ in %q", value)
	}

	for _, raw := range placeholderPattern.FindAllString(value, -1) {
		p := parsePlaceholder(raw)
		switch {
		case p.unknown:
			c.add(where, "%s isn't a placeholder (FORMAT.md, Values)", raw)
			continue
		case p.kind == "postgres" && t.Postgres == nil:
			c.add(where, "%s needs postgres = \"<plan>\"", raw)
		case p.kind == "redis" && t.Redis == nil:
			c.add(where, "%s needs redis = \"<plan>\"", raw)
		case p.kind == "storage" && !t.Storage:
			c.add(where, "%s needs storage = \"tigris\"", raw)
		}

		switch ctx {
		case inSecrets:
			if p.kind == "secrets" {
				c.add(where, "%s goes only in a step's copy", raw)
			}
		case inEnv:
			if p.secret {
				c.add(where, "%s is a secret value: it goes only in [secrets], since [env] ends up in fly.toml", raw)
			}
		case inDefault:
			if p.kind != "random" && p.kind != "hex" {
				c.add(where, "a default is plain text, ${random:N} or ${hex:N}, not %s", raw)
			}
		case inStep:
			switch p.kind {
			case "app":
			case "secrets":
				c.add(where, "%s must be the whole copy, with nothing around it", raw)
			default:
				c.add(where, "a step can hold ${app.name}, ${app.host} and ${app.url}, not %s", raw)
			}
		}
	}
}

// Values holds what the launch knows when it fills a value: the app's name and
// address and each service's details, such as "postgres.host".
type Values struct {
	AppName string
	AppHost string
	AppURL  string
	Service map[string]string
}

func NewValues(app string) *Values {
	return &Values{
		AppName: app,
		AppHost: app + ".fly.dev",
		AppURL:  "https://" + app + ".fly.dev",
		Service: map[string]string{},
	}
}

// Fill replaces each placeholder in a checked value. ${random:N} and ${hex:N}
// give a new value each time. ${secrets.NAME} is left as it is.
func (v *Values) Fill(value string) (string, error) {
	var err error
	out := placeholderPattern.ReplaceAllStringFunc(value, func(raw string) string {
		p := parsePlaceholder(raw)
		if p.unknown {
			err = fmt.Errorf("%s isn't a placeholder", raw)
			return raw
		}
		switch p.kind {
		case "random":
			n, _ := strconv.Atoi(p.arg)
			return RandomString(n)
		case "hex":
			n, _ := strconv.Atoi(p.arg)
			return RandomHex(n)
		case "app":
			switch p.arg {
			case "name":
				return v.AppName
			case "host":
				return v.AppHost
			default:
				return v.AppURL
			}
		case "secrets":
			return raw
		}
		filled, ok := v.Service[p.kind+"."+p.arg]
		if !ok {
			err = fmt.Errorf("%s has no value: the launch didn't create %s", raw, p.kind)
			return raw
		}
		return filled
	})
	return out, err
}

const alphanumeric = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// RandomString gives n random letters and digits.
func RandomString(n int) string {
	out := make([]byte, 0, n)
	buf := make([]byte, n+8)
	for len(out) < n {
		if _, err := rand.Read(buf); err != nil {
			panic(err)
		}
		for _, b := range buf {
			if b < 248 && len(out) < n {
				out = append(out, alphanumeric[int(b)%len(alphanumeric)])
			}
		}
	}
	return string(out)
}

// RandomHex gives n random bytes as 2n hex characters.
func RandomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buf)
}

// SetPostgres fills postgres.* from the connection URL that fly mpg attach
// printed. A pooler host becomes the cluster's direct host.
func (v *Values) SetPostgres(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User == nil {
		return fmt.Errorf("can't read the Postgres URL")
	}
	host := u.Hostname()
	if rest, ok := strings.CutPrefix(host, "pgbouncer."); ok {
		host = "direct." + rest
		if u.Port() != "" {
			u.Host = host + ":" + u.Port()
		} else {
			u.Host = host
		}
	}
	port := u.Port()
	if port == "" {
		port = "5432"
	}
	password, _ := u.User.Password()

	v.Service["postgres.url"] = u.String()
	v.Service["postgres.host"] = host
	v.Service["postgres.port"] = port
	v.Service["postgres.user"] = u.User.Username()
	v.Service["postgres.password"] = password
	v.Service["postgres.database"] = strings.TrimPrefix(u.Path, "/")
	return nil
}

// storageSecretNames are the secrets that fly storage create sets on the app,
// and the values they hold.
var storageSecretNames = map[string]string{
	"AWS_ACCESS_KEY_ID":     "storage.access_key_id",
	"AWS_SECRET_ACCESS_KEY": "storage.secret_access_key",
	"AWS_REGION":            "storage.region",
	"AWS_ENDPOINT_URL_S3":   "storage.endpoint",
	"BUCKET_NAME":           "storage.bucket",
}

// SetStorage fills storage.* from the NAME: value lines that fly storage
// create printed.
func (v *Values) SetStorage(output string) error {
	for _, line := range strings.Split(output, "\n") {
		name, value, ok := strings.Cut(strings.TrimSpace(line), ": ")
		if !ok {
			continue
		}
		if key, known := storageSecretNames[name]; known {
			v.Service[key] = strings.TrimSpace(value)
		}
	}
	for name, key := range storageSecretNames {
		if v.Service[key] == "" {
			return fmt.Errorf("fly storage create printed no %s", name)
		}
	}
	return nil
}

var redisURLPattern = regexp.MustCompile(`rediss?://\S+`)

// SetRedis fills redis.url from what fly redis create printed.
func (v *Values) SetRedis(output string) error {
	m := redisURLPattern.FindString(stripANSI(output))
	if m == "" {
		return fmt.Errorf("fly redis create printed no redis:// URL")
	}
	v.Service["redis.url"] = strings.TrimRight(m, ".,")
	return nil
}

var ansiPattern = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func stripANSI(s string) string { return ansiPattern.ReplaceAllString(s, "") }

// SecretCopy names the secret when a step's copy is one ${secrets.NAME}.
func SecretCopy(copy string) (string, bool) {
	m := secretCopy.FindStringSubmatch(copy)
	if m == nil {
		return "", false
	}
	return m[1], true
}
