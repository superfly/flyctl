package certificates

import (
	"context"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"

	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

// commandContext parses args with cmd's flags and returns a context for its run function,
// plus the command's stdout.
func commandContext(t *testing.T, cmd *cobra.Command, client *mock.FlapsClient, args ...string) (context.Context, func() string) {
	t.Helper()
	require.NoError(t, cmd.Flags().Parse(args))
	io, _, out, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), io)
	ctx = config.NewContext(ctx, &config.Config{})
	ctx = appconfig.WithName(ctx, "test-app")
	ctx = flag.NewContext(ctx, cmd.Flags())
	ctx = flapsutil.NewContextWithClient(ctx, client)

	return ctx, out.String
}

func detail(keyTypes []string, issued ...string) *fly.CertificateDetailResponse {
	resp := &fly.CertificateDetailResponse{Hostname: "example.com", KeyTypes: keyTypes}
	if len(issued) > 0 {
		cert := fly.CertificateDetail{Source: "fly", Status: "active"}
		for _, k := range issued {
			cert.Issued = append(cert.Issued, fly.IssuedCertInfo{KeyType: k, ExpiresAt: time.Now().Add(60 * 24 * time.Hour)})
		}
		resp.Certificates = []fly.CertificateDetail{cert}
	}

	return resp
}

func TestCertificatesAddSendsKeyTypes(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{name: "none", args: []string{"example.com"}},
		{name: "one", args: []string{"example.com", "--key-type", "ecdsa-p384"}, want: []string{"ecdsa-p384"}},
		{name: "repeated", args: []string{"example.com", "--key-type", "ECDSA-P384", "--key-type", " rsa-2048"}, want: []string{"ecdsa-p384", "rsa-2048"}},
		{name: "comma separated", args: []string{"example.com", "--key-type", "ecdsa-p384,rsa-2048"}, want: []string{"ecdsa-p384", "rsa-2048"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got fly.CreateCertificateRequest
			client := &mock.FlapsClient{
				CreateACMECertificateFunc: func(_ context.Context, appName string, req fly.CreateCertificateRequest) (*fly.CertificateDetailResponse, error) {
					require.Equal(t, "test-app", appName)
					got = req
					return detail([]string{"ecdsa-p384", "rsa-2048"}), nil
				},
			}
			ctx, _ := commandContext(t, newCertificatesAdd(), client, tc.args...)

			require.NoError(t, runCertificatesAdd(ctx))
			require.Equal(t, "example.com", got.Hostname)
			require.Equal(t, tc.want, got.KeyTypes)
		})
	}
}

func TestCertificatesUpdate(t *testing.T) {
	t.Run("sets key types and reports the replacement", func(t *testing.T) {
		var got fly.UpdateCertificateRequest
		client := &mock.FlapsClient{
			UpdateCertificateFunc: func(_ context.Context, appName, hostname string, req fly.UpdateCertificateRequest) (*fly.CertificateDetailResponse, error) {
				require.Equal(t, "test-app", appName)
				require.Equal(t, "example.com", hostname)
				got = req
				return detail([]string{"ecdsa-p384"}, "ecdsa-p256", "rsa-2048"), nil
			},
		}
		ctx, out := commandContext(t, newCertificatesUpdate(), client, "example.com", "--key-type", "ecdsa-p384", "--yes")

		require.NoError(t, runCertificatesUpdate(ctx))
		require.Equal(t, []string{"ecdsa-p384"}, got.KeyTypes)
		require.Contains(t, out(), "Key types for example.com: ecdsa-p384")
		require.Contains(t, out(), "Requesting new certificates for ecdsa-p384.")
	})

	t.Run("goes back to the defaults", func(t *testing.T) {
		called := false
		client := &mock.FlapsClient{
			UpdateCertificateFunc: func(_ context.Context, _, _ string, req fly.UpdateCertificateRequest) (*fly.CertificateDetailResponse, error) {
				called = true
				require.Nil(t, req.KeyTypes)
				return detail([]string{"ecdsa-p256", "rsa-2048"}, "ecdsa-p256", "rsa-2048"), nil
			},
		}
		ctx, out := commandContext(t, newCertificatesUpdate(), client, "example.com", "--default-key-types", "--yes")

		require.NoError(t, runCertificatesUpdate(ctx))
		require.True(t, called)
		require.NotContains(t, out(), "Requesting")
	})

	t.Run("asks first, so it needs --yes without a terminal", func(t *testing.T) {
		client := &mock.FlapsClient{
			UpdateCertificateFunc: func(context.Context, string, string, fly.UpdateCertificateRequest) (*fly.CertificateDetailResponse, error) {
				t.Fatal("updated without confirmation")
				return nil, nil
			},
		}
		ctx, _ := commandContext(t, newCertificatesUpdate(), client, "example.com", "--key-type", "ecdsa-p384")

		require.Error(t, runCertificatesUpdate(ctx))
	})

	t.Run("needs exactly one of --key-type and --default-key-types", func(t *testing.T) {
		for _, args := range [][]string{
			{"example.com"},
			{"example.com", "--key-type", "ecdsa-p384", "--default-key-types"},
		} {
			ctx, _ := commandContext(t, newCertificatesUpdate(), &mock.FlapsClient{}, args...)
			require.Error(t, runCertificatesUpdate(ctx), "args %v", args)
		}
	})
}

func TestPendingKeyTypes(t *testing.T) {
	// Nothing issued yet: the first certificates get the key types, nothing to replace.
	require.Empty(t, pendingKeyTypes(detail([]string{"ecdsa-p384", "rsa-2048"})))
	// The old certificate stays until it expires, so a new one alongside it isn't pending.
	require.Empty(t, pendingKeyTypes(detail([]string{"ecdsa-p384", "rsa-2048"}, "ecdsa-p256", "rsa-2048", "ecdsa-p384")))
	require.Equal(t, []string{"ecdsa-p384"}, pendingKeyTypes(detail([]string{"ecdsa-p384", "rsa-2048"}, "ecdsa-p256", "rsa-2048")))
}

func TestConfirmKeyTypesWarnsWhenOneTypeIsLeft(t *testing.T) {
	for _, tc := range []struct {
		keyTypes []string
		want     []string
		notWant  []string
	}{
		{
			keyTypes: []string{"ecdsa-p384"},
			want:     []string{"example.com will only get an ECDSA certificate: RSA certificates won't be issued or renewed.", "Clients that don't support ECDSA can't connect once any current RSA certificate expires."},
		},
		{
			keyTypes: []string{"rsa-3072"},
			want:     []string{"example.com will only get an RSA certificate: ECDSA certificates won't be issued or renewed."},
			notWant:  []string{"can't connect"},
		},
		{keyTypes: []string{"ecdsa-p384", "rsa-3072"}, notWant: []string{"will only get"}},
		{keyTypes: nil, notWant: []string{"will only get"}},
	} {
		io, _, _, errOut := iostreams.Test()
		ctx := iostreams.NewContext(t.Context(), io)
		// Without a terminal the prompt itself fails; only the warning matters here.
		_, _ = confirmKeyTypes(ctx, io, "test-app", "example.com", tc.keyTypes)
		for _, s := range tc.want {
			require.Contains(t, errOut.String(), s, "key types %v", tc.keyTypes)
		}
		for _, s := range tc.notWant {
			require.NotContains(t, errOut.String(), s, "key types %v", tc.keyTypes)
		}
	}
}
