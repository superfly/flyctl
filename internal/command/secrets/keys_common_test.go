package secrets

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
)

func TestSplitLabelKeyver(t *testing.T) {
	cases := []struct {
		label      string
		wantVer    Keyver
		wantPrefix string
		wantErr    bool
	}{
		{label: "signing", wantVer: KeyverUnspec, wantPrefix: "signing"},
		{label: "signingv3", wantVer: 3, wantPrefix: "signing"},
		{label: "signing_v0", wantVer: 0, wantPrefix: "signing_"},
		{label: "v1", wantVer: 1, wantPrefix: ""},
		{label: "foov1v2", wantVer: 2, wantPrefix: "foov1"},
		{label: "key-v9223372036854775807", wantVer: KeyverMax, wantPrefix: "key-"},
		// A 19-digit number above int64 max is not a version.
		{label: "keyv9999999999999999999", wantVer: KeyverUnspec, wantPrefix: "keyv9999999999999999999"},
		// More than 19 digits never matches the version pattern.
		{label: "keyv12345678901234567890", wantVer: KeyverUnspec, wantPrefix: "keyv12345678901234567890"},
		{label: "", wantErr: true},
		{label: "has/slash", wantErr: true},
		{label: "has:colon", wantErr: true},
		{label: "has,comma", wantErr: true},
		{label: "has space", wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.label, func(t *testing.T) {
			ver, prefix, err := SplitLabelKeyver(c.label)
			if c.wantErr {
				require.Error(t, err)
				assert.Equal(t, KeyverUnspec, ver)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, c.wantVer, ver)
			assert.Equal(t, c.wantPrefix, prefix)
		})
	}
}

func TestJoinLabelVersionRoundTrips(t *testing.T) {
	assert.Equal(t, "signing", JoinLabelVersion(KeyverUnspec, "signing"))
	for _, v := range []Keyver{0, 1, 42, KeyverMax} {
		label := JoinLabelVersion(v, "signing")
		ver, prefix, err := SplitLabelKeyver(label)
		require.NoError(t, err)
		assert.Equal(t, v, ver)
		assert.Equal(t, "signing", prefix)
	}
}

func TestKeyverIncrAndString(t *testing.T) {
	next, err := Keyver(4).Incr()
	require.NoError(t, err)
	assert.Equal(t, Keyver(5), next)

	_, err = KeyverMax.Incr()
	assert.Error(t, err)

	assert.Equal(t, "unspec", KeyverUnspec.String())
	assert.Equal(t, "12", Keyver(12).String())
}

func TestCompareKeyver(t *testing.T) {
	assert.Equal(t, -1, CompareKeyver(1, 2))
	assert.Equal(t, 0, CompareKeyver(2, 2))
	assert.Equal(t, 1, CompareKeyver(3, 2))
	assert.Equal(t, -1, CompareKeyver(KeyverUnspec, 0))
}

func TestSemanticTypeMapping(t *testing.T) {
	for _, st := range []string{SECRETKEY_TYPE_HS256, SECRETKEY_TYPE_HS384, SECRETKEY_TYPE_HS512, SECRETKEY_TYPE_ES256, SECRETKEY_TYPE_NACL_AUTH} {
		sem, err := SecretTypeToSemanticType(st)
		require.NoError(t, err, st)
		assert.Equal(t, SemTypeSigning, sem, st)
	}
	for _, st := range []string{SECRETKEY_TYPE_NACL_SECRETBOX, SECRETKEY_TYPE_XAES256GCM} {
		sem, err := SecretTypeToSemanticType(st)
		require.NoError(t, err, st)
		assert.Equal(t, SemTypeEncrypting, sem, st)
	}
	_, err := SecretTypeToSemanticType(SECRETKEY_TYPE_NACL_BOX)
	assert.Error(t, err, "public-key types are not supported")

	// The preferred type for each semantic type is the first one listed.
	st, err := SemanticTypeToSecretType(SemTypeSigning)
	require.NoError(t, err)
	assert.Equal(t, SECRETKEY_TYPE_NACL_AUTH, st)
	st, err = SemanticTypeToSecretType(SemTypeEncrypting)
	require.NoError(t, err)
	assert.Equal(t, SECRETKEY_TYPE_NACL_SECRETBOX, st)
	_, err = SemanticTypeToSecretType("publicsigning")
	assert.ErrorContains(t, err, "use one of")

	assert.Equal(t, []SemanticType{SemTypeSigning, SemTypeEncrypting}, SupportedSemanticTypes)
}

func TestCompareSecretsSortsByNameThenVersion(t *testing.T) {
	keys := []fly.SecretKey{
		{Name: "signingv10"},
		{Name: "encv1"},
		{Name: "signingv2"},
		{Name: "signing"},
		{Name: "bad/label"},
	}
	slices.SortFunc(keys, compareSecrets)
	var names []string
	for _, k := range keys {
		names = append(names, k.Name)
	}
	// Versions sort numerically (v2 before v10); an unversioned label sorts first.
	assert.Equal(t, []string{"bad/label", "encv1", "signing", "signingv2", "signingv10"}, names)
}

func TestSecretTypeToString(t *testing.T) {
	assert.Equal(t, "hs256", secretTypeToString("SECRET_TYPE_KMS_HS256"))
	assert.Equal(t, "nacl_auth", secretTypeToString(SECRETKEY_TYPE_NACL_AUTH))
}
