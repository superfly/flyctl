package apptemplate

import (
	"crypto/ecdh"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"slices"
)

var rsaBits = map[string]int{"2048": 2048, "3072": 3072, "4096": 4096}

func (p placeholder) isKey() bool {
	return p.kind == "rsa_pem" || p.kind == "rsa_jwks" || p.kind == "vapid"
}

func isKey(value string) bool {
	return placeholderPattern.FindString(value) == value && value != "" && parsePlaceholder(value).isKey()
}

func (t *Template) keyNamed(name string) bool {
	return slices.ContainsFunc(t.Secrets, func(s Pair) bool { return s.Name == name && isKey(s.Value) })
}

type keys struct {
	vapid *ecdh.PrivateKey
}

func (k *keys) fill(value string) (string, error) {
	p := parsePlaceholder(value)
	switch {
	case p.unknown:
	case p.kind == "rsa_pem" || p.kind == "rsa_jwks":
		key, err := rsa.GenerateKey(rand.Reader, rsaBits[p.arg])
		if err != nil {
			return "", err
		}
		if p.kind == "rsa_jwks" {
			return rsaJWKS(key)
		}

		return rsaPEM(key)
	case p.kind == "vapid":
		if k.vapid == nil {
			pair, err := ecdh.P256().GenerateKey(rand.Reader)
			if err != nil {
				return "", err
			}
			k.vapid = pair
		}
		if p.arg == "public_key" {
			return base64.RawURLEncoding.EncodeToString(k.vapid.PublicKey().Bytes()), nil
		}

		return base64.RawURLEncoding.EncodeToString(k.vapid.Bytes()), nil
	}

	return "", fmt.Errorf("%s isn't a key", value)
}

func rsaPEM(key *rsa.PrivateKey) (string, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), nil
}

type jwk struct {
	Kty string `json:"kty"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	N   string `json:"n"`
	E   string `json:"e"`
	D   string `json:"d"`
	P   string `json:"p"`
	Q   string `json:"q"`
	Dp  string `json:"dp"`
	Dq  string `json:"dq"`
	Qi  string `json:"qi"`
}

func rsaJWKS(key *rsa.PrivateKey) (string, error) {
	kid := make([]byte, 8)
	if _, err := rand.Read(kid); err != nil {
		return "", err
	}
	enc := func(n *big.Int) string { return base64.RawURLEncoding.EncodeToString(n.Bytes()) }
	out, err := json.Marshal(map[string][]jwk{"keys": {{
		Kty: "RSA",
		Use: "sig",
		Alg: "RS256",
		Kid: hex.EncodeToString(kid),
		N:   enc(key.N),
		E:   enc(big.NewInt(int64(key.E))),
		D:   enc(key.D),
		P:   enc(key.Primes[0]),
		Q:   enc(key.Primes[1]),
		Dp:  enc(key.Precomputed.Dp),
		Dq:  enc(key.Precomputed.Dq),
		Qi:  enc(key.Precomputed.Qinv),
	}}})

	return string(out), err
}

func (t *Template) checkKeys(c *checker) {
	var private, public bool
	for _, s := range t.Secrets {
		private = private || s.Value == "${vapid.private_key}"
		public = public || s.Value == "${vapid.public_key}"
	}
	if private != public {
		c.add("[secrets]", "${vapid.private_key} and ${vapid.public_key} go together")
	}
}

func (t *Template) checkSecretFile(c *checker, f Pair) {
	where := "[secret_files] " + f.Name
	if hasUnclosed(f.Value) {
		c.add(where, "an unclosed ${ in %q", f.Value)
	}
	for _, raw := range placeholderPattern.FindAllString(f.Value, -1) {
		p := parsePlaceholder(raw)
		if p.kind != "secrets" || p.unknown {
			c.add(where, "a file is text and ${secrets.NAME}, not %s", raw)
			continue
		}
		i := slices.IndexFunc(t.Secrets, func(s Pair) bool { return s.Name == p.arg })
		if i < 0 {
			c.add(where, "%s isn't in [secrets]", raw)
			continue
		}
		for _, inner := range placeholderPattern.FindAllString(t.Secrets[i].Value, -1) {
			if kind := parsePlaceholder(inner).kind; kind != "random" && kind != "hex" {
				c.add(where, "%s holds %s: a file takes only secrets of text, ${random:N} and ${hex:N}", raw, inner)
			}
		}
	}
}

// A [[files]] secret_name entry in fly.toml reads its secret as base64.
func fillSecretFile(value string, secrets map[string]string) string {
	text := stepValue.ReplaceAllStringFunc(value, func(raw string) string {
		return secrets[parsePlaceholder(raw).arg]
	})
	return base64.StdEncoding.EncodeToString([]byte(text))
}
