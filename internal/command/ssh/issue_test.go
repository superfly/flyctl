package ssh

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"golang.org/x/crypto/ssh"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

func runIssueForTest(t *testing.T, args ...string) error {
	t.Helper()

	return runIssueWithOrgEnv(t, "", args...)
}

func runIssueWithOrgEnv(t *testing.T, orgEnv string, args ...string) error {
	t.Helper()
	_, err := runIssueCapturingPrincipals(t, orgEnv, args...)

	return err
}

// runIssueCapturingPrincipals is runIssueWithOrgEnv, and also returns the
// principals sent to the API.
func runIssueCapturingPrincipals(t *testing.T, orgEnv string, args ...string) ([]string, error) {
	t.Helper()
	t.Setenv("FLY_ORG", orgEnv)

	var principals []string
	io, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), io)
	ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
		GetOrganizationFunc: func(_ context.Context, slug string) (*uiex.Organization, error) {
			require.Equal(t, "acme", slug)

			return &uiex.Organization{Slug: slug}, nil
		},
	})
	ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
		IssueSSHCertificateFunc: func(_ context.Context, _ string, p []string, _ []string, _ *int, _ ed25519.PublicKey) (*fly.IssuedCertificate, error) {
			principals = p

			return &fly.IssuedCertificate{Certificate: "new-cert"}, nil
		},
	})

	cmd := newIssue()
	require.NoError(t, cmd.Flags().Parse(args))

	err := runSSHIssue(flag.NewContext(ctx, cmd.Flags()))

	return principals, err
}

func requireCredential(t *testing.T, path string) {
	t.Helper()

	key, err := os.ReadFile(path)
	require.NoError(t, err)
	_, err = ssh.ParseRawPrivateKey(key)
	require.NoError(t, err)

	cert, err := os.ReadFile(path + "-cert.pub")
	require.NoError(t, err)
	require.Equal(t, "new-cert", string(cert))
}

// requireRejected checks that, with no one to ask for another path, fly ssh
// issue says why the path was rejected rather than only that it can't prompt,
// and that the error is still recognised as a non-interactive one.
func requireRejected(t *testing.T, err error, want string) {
	t.Helper()

	require.Error(t, err)
	require.True(t, prompt.IsNonInteractive(err), "lost the non-interactive error: %v", err)
	require.NotContains(t, err.Error(), "non interactive", "got only the prompt error: %v", err)
	require.Contains(t, err.Error(), want)
}

func TestIssueOverwritesFlyKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "id_fly")
	require.NoError(t, runIssueForTest(t, "acme", path))
	first, err := os.ReadFile(path)
	require.NoError(t, err)

	// longer than the new one, so leftovers would show
	require.NoError(t, os.WriteFile(path+"-cert.pub", []byte("an old and longer certificate"), 0o600))

	require.NoError(t, runIssueForTest(t, "acme", path, "--overwrite"))
	requireCredential(t, path)
	second, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEqual(t, first, second)
}

func TestIssueRefusesToOverwriteOtherFiles(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	otherKey, err := ssh.MarshalPrivateKey(priv, "me@fly.io.example")
	require.NoError(t, err)

	for name, content := range map[string][]byte{
		"plain text mentioning fly.io": []byte("fly.io"),
		"another key":                  pem.EncodeToMemory(otherKey),
		"truncated":                    MarshalED25519PrivateKey(priv, "fly.io")[:80],
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "id_other")
			require.NoError(t, os.WriteFile(path, content, 0o600))

			err := runIssueForTest(t, "acme", path, "--overwrite")
			requireRejected(t, err, path+" exists, but isn't a fly.io ed25519 private key")

			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, content, after)
			require.NoFileExists(t, path+"-cert.pub")
		})
	}
}

func TestIssueExistingCertificateLeavesNoKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "id_fly")
	require.NoError(t, os.WriteFile(path+"-cert.pub", []byte("old-cert"), 0o600))

	err := runIssueForTest(t, "acme", path)
	requireRejected(t, err, "can't open certificate file: open "+path+"-cert.pub")
	require.ErrorIs(t, err, fs.ErrExist)
	require.NoFileExists(t, path)

	cert, err := os.ReadFile(path + "-cert.pub")
	require.NoError(t, err)
	require.Equal(t, "old-cert", string(cert))
}

func TestIssueOverwriteExistingCertificateWithoutKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "id_work")
	require.NoError(t, os.WriteFile(path+"-cert.pub", []byte("other-ca-cert"), 0o600))

	err := runIssueForTest(t, "acme", path, "--overwrite")
	require.True(t, prompt.IsNonInteractive(err), "got %v", err)
	require.NoFileExists(t, path)

	cert, err := os.ReadFile(path + "-cert.pub")
	require.NoError(t, err)
	require.Equal(t, "other-ca-cert", string(cert))
}

func TestIssueOverwriteCreatesNewCredential(t *testing.T) {
	path := filepath.Join(t.TempDir(), "id_fly")
	require.NoError(t, runIssueForTest(t, "acme", path, "--overwrite"))
	requireCredential(t, path)
}

func TestIssueOverwriteKeepsKeyWhenCertificateFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "id_fly")
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	key := MarshalED25519PrivateKey(priv, "fly.io")
	require.NoError(t, os.WriteFile(path, key, 0o600))
	require.NoError(t, os.Mkdir(path+"-cert.pub", 0o700)) // can't be opened for writing

	err = runIssueForTest(t, "acme", path, "--overwrite")
	requireRejected(t, err, "can't open certificate file: open "+path+"-cert.pub")

	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, key, after)
}

func TestIssueUsesLoneArgumentAsPathWithOrgFlag(t *testing.T) {
	path := filepath.Join(t.TempDir(), "id_fly")
	require.NoError(t, runIssueForTest(t, "--org", "acme", path))
	requireCredential(t, path)
}

func TestIssueUsesLoneArgumentAsPathWithOrgEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), "id_fly")
	require.NoError(t, runIssueWithOrgEnv(t, "acme", path))
	requireCredential(t, path)
}

func TestIssueUsesEmailAsPrincipalWithOrgFlag(t *testing.T) {
	path := filepath.Join(t.TempDir(), "id_fly")
	principals, err := runIssueCapturingPrincipals(t, "", "--org", "acme", "me@example.com", path)
	require.NoError(t, err)
	require.Equal(t, "me", principals[len(principals)-1])
	requireCredential(t, path)
}

func failWritesTo(t *testing.T, suffix string) {
	t.Helper()
	orig := writeTemp
	t.Cleanup(func() { writeTemp = orig })
	writeTemp = func(path string, data []byte) (string, error) {
		if strings.HasSuffix(path, suffix) {
			return "", errors.New("disk full")
		}

		return orig(path, data)
	}
}

func TestIssueFailedWriteLeavesNoFiles(t *testing.T) {
	for _, suffix := range []string{"id_fly", "-cert.pub"} {
		t.Run(suffix, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "id_fly")
			failWritesTo(t, suffix)

			require.ErrorContains(t, runIssueForTest(t, "acme", path), "disk full")

			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
}

func TestIssueFailedOverwriteKeepsOldCredential(t *testing.T) {
	for _, suffix := range []string{"id_fly", "-cert.pub"} {
		t.Run(suffix, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "id_fly")
			require.NoError(t, runIssueForTest(t, "acme", path))
			key, err := os.ReadFile(path)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path+"-cert.pub", []byte("old-cert"), 0o600))

			failWritesTo(t, suffix)
			require.ErrorContains(t, runIssueForTest(t, "acme", path, "--overwrite"), "disk full")

			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, key, after)
			cert, err := os.ReadFile(path + "-cert.pub")
			require.NoError(t, err)
			require.Equal(t, "old-cert", string(cert))

			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Len(t, entries, 2, "no temporary files left behind")
		})
	}
}

func TestIssueRejectsUnreadableFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows ignores unix permission bits, so the file stays readable")
	}
	if os.Getuid() == 0 {
		t.Skip("root can read any file")
	}

	path := filepath.Join(t.TempDir(), "id_fly")
	require.NoError(t, os.WriteFile(path, []byte("fly.io"), 0o200))

	err := runIssueForTest(t, "acme", path, "--overwrite")
	requireRejected(t, err, "file exists, but we can't read it to make sure it's safe to overwrite: open "+path+":")
	require.Equal(t, 1, strings.Count(err.Error(), path), "the path should appear once: %v", err)
	require.ErrorIs(t, err, fs.ErrPermission)
}

func TestIssueDotSSHProfile(t *testing.T) {
	profile := t.TempDir()
	t.Setenv("HOME", profile)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", profile)
		require.NoError(t, os.Unsetenv("HOME"))
	}
	dir := filepath.Join(profile, ".ssh")
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, runIssueForTest(t, "acme", "id_test", "--dotssh"))
	requireCredential(t, filepath.Join(dir, "id_test"))
}

func TestIssueDotSSHMissingHome(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	err := runIssueForTest(t, "acme", "id_test", "--dotssh")
	require.ErrorContains(t, err, "locate home directory")
}
