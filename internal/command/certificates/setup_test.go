package certificates

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagnames"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func setupResponse() *fly.CertificateDetailResponse {
	return &fly.CertificateDetailResponse{
		Hostname:      "www.example.com",
		Status:        "pending",
		AcmeRequested: true,
		DNSRequirements: fly.DNSRequirements{
			A:     []string{"66.241.124.1"},
			AAAA:  []string{"2a09:8280:1::1"},
			CNAME: "my-app.fly.dev",
		},
	}
}

// setupContext parses args with the real `certs setup` flag set and wires
// everything runCertificatesSetup reads: the flaps client, the app name, the
// hostname argument and the --json setting.
func setupContext(t *testing.T, args []string, check func(ctx context.Context, appName, hostname string) (*fly.CertificateDetailResponse, error)) (ctx context.Context, stdout, stderr func() string) {
	t.Helper()

	// Parsing --json through the command's own flags fails if the flag is
	// ever dropped from newCertificatesSetup.
	cmd := newCertificatesSetup()
	require.NoError(t, cmd.Flags().Parse(args))
	jsonOutput, err := cmd.Flags().GetBool(flagnames.JSONOutput)
	require.NoError(t, err)

	ios, _, out, errOut := iostreams.Test()

	ctx = iostreams.NewContext(context.Background(), ios)
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: jsonOutput})
	ctx = flag.NewContext(ctx, cmd.Flags())
	ctx = appconfig.WithName(ctx, "my-app")
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{CheckCertificateFunc: check})

	return ctx, out.String, errOut.String
}

func TestCertificatesSetupJSON(t *testing.T) {
	want := setupResponse()

	var gotApp, gotHost string
	ctx, stdout, stderr := setupContext(t, []string{"--json", "www.example.com"}, func(_ context.Context, appName, hostname string) (*fly.CertificateDetailResponse, error) {
		gotApp, gotHost = appName, hostname
		return want, nil
	})

	require.NoError(t, runCertificatesSetup(ctx))

	assert.Equal(t, "my-app", gotApp)
	assert.Equal(t, "www.example.com", gotHost)

	// stdout must be exactly one JSON document so scripts can pipe it straight
	// into a parser; Unmarshal rejects any human text before or after it.
	var got fly.CertificateDetailResponse
	require.NoError(t, json.Unmarshal([]byte(stdout()), &got), "stdout is not a single JSON document:\n%s", stdout())
	assert.Equal(t, *want, got)
	assert.Empty(t, stderr())
}

func TestCertificatesSetupHumanOutput(t *testing.T) {
	ctx, stdout, _ := setupContext(t, []string{"www.example.com"}, func(context.Context, string, string) (*fly.CertificateDetailResponse, error) {
		return setupResponse(), nil
	})

	require.NoError(t, runCertificatesSetup(ctx))

	out := stdout()
	assert.Contains(t, out, "DNS Setup Options")
	assert.Contains(t, out, "my-app.fly.dev", "human output should include the CNAME target")
	assert.Contains(t, out, "66.241.124.1", "human output should include the A record")
}

func TestCertificatesSetupErrorWritesNothing(t *testing.T) {
	for name, args := range map[string][]string{
		"json":  {"--json", "www.example.com"},
		"human": {"www.example.com"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, stdout, _ := setupContext(t, args, func(context.Context, string, string) (*fly.CertificateDetailResponse, error) {
				return nil, errors.New("certificate not found")
			})

			assert.EqualError(t, runCertificatesSetup(ctx), "certificate not found")
			assert.Empty(t, stdout())
		})
	}
}

func TestCertificatesSetupJSONIncludesDNSOptions(t *testing.T) {
	resp := setupResponse()
	ctx, stdout, stderr := setupContext(t, []string{"--json", "www.example.com"}, func(_ context.Context, appName, hostname string) (*fly.CertificateDetailResponse, error) {
		return resp, nil
	})

	require.NoError(t, runCertificatesSetup(ctx))
	assert.Empty(t, stderr())

	var got CertificatesSetupResponse
	require.NoError(t, json.Unmarshal([]byte(stdout()), &got))

	assert.Equal(t, "www.example.com", got.Hostname)
	assert.Equal(t, "www.example.com", got.DNSOptions.Hostname)
	assert.False(t, got.DNSOptions.IsApex)

	require.Len(t, got.DNSOptions.RoutingOptions, 2)
	assert.Equal(t, RoutingKindAddresses, got.DNSOptions.RoutingOptions[0].Kind)
	assert.Equal(t, "A and AAAA Records", got.DNSOptions.RoutingOptions[0].Name)
	assert.True(t, got.DNSOptions.RoutingOptions[0].Recommended)
	require.Len(t, got.DNSOptions.RoutingOptions[0].Records, 2)
	assert.Equal(t, "A", got.DNSOptions.RoutingOptions[0].Records[0].Type)
	assert.Equal(t, "66.241.124.1", got.DNSOptions.RoutingOptions[0].Records[0].Value)
	assert.Equal(t, "AAAA", got.DNSOptions.RoutingOptions[0].Records[1].Type)
	assert.Equal(t, "2a09:8280:1::1", got.DNSOptions.RoutingOptions[0].Records[1].Value)

	assert.Equal(t, RoutingKindCNAME, got.DNSOptions.RoutingOptions[1].Kind)
	assert.Equal(t, "CNAME Record", got.DNSOptions.RoutingOptions[1].Name)
	assert.False(t, got.DNSOptions.RoutingOptions[1].Recommended)
	require.Len(t, got.DNSOptions.RoutingOptions[1].Records, 1)
	assert.Equal(t, "CNAME", got.DNSOptions.RoutingOptions[1].Records[0].Type)
	assert.Equal(t, "my-app.fly.dev", got.DNSOptions.RoutingOptions[1].Records[0].Value)
}

func TestCertificatesSetupJSON_ApexHidesCNAME(t *testing.T) {
	resp := setupResponse()
	resp.Hostname = "example.com"
	ctx, stdout, _ := setupContext(t, []string{"--json", "example.com"}, func(_ context.Context, appName, hostname string) (*fly.CertificateDetailResponse, error) {
		return resp, nil
	})

	require.NoError(t, runCertificatesSetup(ctx))

	var got CertificatesSetupResponse
	require.NoError(t, json.Unmarshal([]byte(stdout()), &got))

	assert.True(t, got.DNSOptions.IsApex)
	require.Len(t, got.DNSOptions.RoutingOptions, 1, "apex domain must not include CNAME in routing options")
	assert.Equal(t, "A and AAAA Records", got.DNSOptions.RoutingOptions[0].Name)
	assert.False(t, got.DNSOptions.RoutingOptions[0].Recommended, "single routing option should not be marked recommended")
}

func TestCertificatesSetupJSON_WildcardACME(t *testing.T) {
	resp := setupResponse()
	resp.Hostname = "*.example.com"
	resp.DNSRequirements.ACMEChallenge.Name = "_acme-challenge.example.com"
	resp.DNSRequirements.ACMEChallenge.Target = "example.com.fw3d.flydns.net"
	resp.DNSRequirements.Ownership.Name = "_fly-ownership.example.com"
	resp.DNSRequirements.Ownership.AppValue = "app-token"

	ctx, stdout, _ := setupContext(t, []string{"--json", "*.example.com"}, func(_ context.Context, appName, hostname string) (*fly.CertificateDetailResponse, error) {
		return resp, nil
	})

	require.NoError(t, runCertificatesSetup(ctx))

	var got CertificatesSetupResponse
	require.NoError(t, json.Unmarshal([]byte(stdout()), &got))

	require.Len(t, got.DNSOptions.AdditionalRecords, 1)
	acmeRec := got.DNSOptions.AdditionalRecords[0]
	assert.Equal(t, AdditionalKindACMEChallenge, acmeRec.Kind)
	assert.Equal(t, "CNAME", acmeRec.Type)
	assert.Equal(t, "_acme-challenge.example.com", acmeRec.Name)
	assert.Equal(t, "example.com.fw3d.flydns.net", acmeRec.Value)
	assert.Equal(t, "ACME DNS Challenge", acmeRec.Title)
	assert.Contains(t, acmeRec.Purpose, "Required to issue fly-managed wildcard certificates.")
}

func TestCertificatesSetupJSON_CustomWildcardOwnership(t *testing.T) {
	resp := setupResponse()
	resp.Hostname = "*.example.com"
	resp.AcmeRequested = false
	resp.DNSRequirements.ACMEChallenge.Name = "_acme-challenge.example.com"
	resp.DNSRequirements.ACMEChallenge.Target = "example.com.fw3d.flydns.net"
	resp.Certificates = []fly.CertificateDetail{
		{
			Source: "custom",
			Status: "pending_ownership",
		},
	}
	resp.DNSRequirements.Ownership.Name = "_fly-ownership.example.com"
	resp.DNSRequirements.Ownership.AppValue = "fly-verify-token-12345"

	ctx, stdout, _ := setupContext(t, []string{"--json", "*.example.com"}, func(_ context.Context, appName, hostname string) (*fly.CertificateDetailResponse, error) {
		return resp, nil
	})

	require.NoError(t, runCertificatesSetup(ctx))

	var got CertificatesSetupResponse
	require.NoError(t, json.Unmarshal([]byte(stdout()), &got))

	require.Len(t, got.DNSOptions.AdditionalRecords, 1)
	ownerRec := got.DNSOptions.AdditionalRecords[0]
	assert.Equal(t, AdditionalKindOwnership, ownerRec.Kind)
	assert.Equal(t, "TXT", ownerRec.Type)
	assert.Equal(t, "_fly-ownership.example.com", ownerRec.Name)
	assert.Equal(t, "fly-verify-token-12345", ownerRec.Value)
	assert.Equal(t, "Ownership TXT Record", ownerRec.Title)
	assert.Contains(t, ownerRec.Purpose, "Required to verify ownership for custom wildcard certificates.")
}

// An ownership requirement without a value has no record to create, so it
// must not show up as a TXT record with an empty value.
func TestCertificatesSetupJSON_OwnershipWithoutValueOmitted(t *testing.T) {
	resp := setupResponse()
	resp.DNSRequirements.Ownership.Name = "_fly-ownership.www.example.com"

	ctx, stdout, _ := setupContext(t, []string{"--json", "www.example.com"}, func(context.Context, string, string) (*fly.CertificateDetailResponse, error) {
		return resp, nil
	})

	require.NoError(t, runCertificatesSetup(ctx))

	var got CertificatesSetupResponse
	require.NoError(t, json.Unmarshal([]byte(stdout()), &got))
	for _, rec := range got.DNSOptions.AdditionalRecords {
		assert.NotEqual(t, AdditionalKindOwnership, rec.Kind)
	}
}

// Adding dns_options must not change anything that was already in the
// output: every existing top-level key keeps its exact value.
func TestCertificatesSetupJSONBackwardCompatible(t *testing.T) {
	resp := setupResponse()
	resp.DNSRequirements.ACMEChallenge.Name = "_acme-challenge.www.example.com"
	resp.DNSRequirements.ACMEChallenge.Target = "www.example.com.fw3d.flydns.net"

	old, err := json.Marshal(resp)
	require.NoError(t, err)
	var want map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(old, &want))

	ctx, stdout, _ := setupContext(t, []string{"--json", "www.example.com"}, func(context.Context, string, string) (*fly.CertificateDetailResponse, error) {
		return resp, nil
	})
	require.NoError(t, runCertificatesSetup(ctx))

	var got map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(stdout()), &got))

	require.Contains(t, got, "dns_options")
	delete(got, "dns_options")
	require.Len(t, got, len(want))
	for k, v := range want {
		assert.JSONEq(t, string(v), string(got[k]), "key %q changed", k)
	}
}

// The human output of `certs setup` for these cases is pinned to what it was
// before dns_options existed (testdata/setup_human_output.json), so changes to
// computeDNSOptions, which drives it, can't change user-visible text unnoticed.
func goldenCases() map[string]struct {
	host string
	resp func() *fly.CertificateDetailResponse
} {
	return map[string]struct {
		host string
		resp func() *fly.CertificateDetailResponse
	}{
		"subdomain": {"www.example.com", setupResponse},
		"apex":      {"example.com", setupResponse},
		"cname_only": {"www.example.com", func() *fly.CertificateDetailResponse {
			r := setupResponse()
			r.DNSRequirements.A, r.DNSRequirements.AAAA = nil, nil

			return r
		}},
		"wildcard_acme": {"*.example.com", func() *fly.CertificateDetailResponse {
			r := setupResponse()
			r.DNSRequirements.ACMEChallenge.Name = "_acme-challenge.example.com"
			r.DNSRequirements.ACMEChallenge.Target = "example.com.fw3d.flydns.net"
			r.DNSRequirements.Ownership.Name = "_fly-ownership.example.com"
			r.DNSRequirements.Ownership.AppValue = "app-token"

			return r
		}},
		"custom_wildcard_ownership": {"*.example.com", func() *fly.CertificateDetailResponse {
			r := setupResponse()
			r.Certificates = []fly.CertificateDetail{{Source: "custom", Status: "pending_ownership"}}
			r.DNSRequirements.Ownership.Name = "_fly-ownership.example.com"
			r.DNSRequirements.Ownership.AppValue = "app-token"

			return r
		}},
		"ownership_without_value": {"www.example.com", func() *fly.CertificateDetailResponse {
			r := setupResponse()
			r.DNSRequirements.Ownership.Name = "_fly-ownership.www.example.com"

			return r
		}},
		"subdomain_acme_and_ownership": {"www.example.com", func() *fly.CertificateDetailResponse {
			r := setupResponse()
			r.DNSRequirements.ACMEChallenge.Name = "_acme-challenge.www.example.com"
			r.DNSRequirements.ACMEChallenge.Target = "www.example.com.fw3d.flydns.net"
			r.DNSRequirements.Ownership.Name = "_fly-ownership.www.example.com"
			r.DNSRequirements.Ownership.AppValue = "app-token"

			return r
		}},
	}
}

func TestCertificatesSetupHumanOutputGolden(t *testing.T) {
	raw, err := os.ReadFile("testdata/setup_human_output.json")
	require.NoError(t, err)
	var golden map[string]string
	require.NoError(t, json.Unmarshal(raw, &golden))

	cases := goldenCases()
	require.Len(t, golden, len(cases))
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			resp := c.resp()
			ctx, stdout, _ := setupContext(t, []string{c.host}, func(context.Context, string, string) (*fly.CertificateDetailResponse, error) {
				return resp, nil
			})
			require.NoError(t, runCertificatesSetup(ctx))
			assert.Equal(t, golden[name], stdout())
		})
	}
}

// Scripts iterate these lists, so they are arrays even when nothing applies.
func TestCertificatesSetupJSONListsAlwaysPresent(t *testing.T) {
	resp := &fly.CertificateDetailResponse{Hostname: "www.example.com"}
	ctx, stdout, _ := setupContext(t, []string{"--json", "www.example.com"}, func(context.Context, string, string) (*fly.CertificateDetailResponse, error) {
		return resp, nil
	})
	require.NoError(t, runCertificatesSetup(ctx))

	var got struct {
		DNSOptions map[string]json.RawMessage `json:"dns_options"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout()), &got))
	assert.JSONEq(t, "[]", string(got.DNSOptions["routing_options"]))
	assert.JSONEq(t, "[]", string(got.DNSOptions["additional_records"]))
}
