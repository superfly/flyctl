package postgres

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/flypg"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
)

func TestExtraFlycastNetworks(t *testing.T) {
	source := &flaps.App{Name: "source", Network: "pgnet", Organization: flaps.AppOrganizationInfo{InternalNumericID: 7, Slug: "personal"}}
	org := &uiex.Organization{InternalNumericID: 7, Slug: "personal", RawSlug: "owner"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"ips":[
			{"ip":"fdaa::1","service_name":null,"network":{"name":"pgnet","org_slug":"owner"}},
			{"ip":"fdaa::2","service_name":null,"network":{"name":"","org_slug":"owner"}},
			{"ip":"fdaa::3","service_name":null,"network":{"name":"apps","org_slug":"other"}},
			{"ip":"fdaa::4","service_name":"specific","network":{"name":"service","org_slug":"owner"}},
			{"ip":"fdaa::5","service_name":"","network":{"name":"legacy","org_slug":"owner"}},
			{"ip":"fdaa::6","network":{"name":"missing","org_slug":"owner"}},
			{"ip":"fdaa::7","service_name":null,"egress":true,"network":{"name":"egress","org_slug":"owner"}},
			{"ip":"2a09:8280::1","service_name":null,"network":{"name":"public","org_slug":"owner"}},
			{"ip":"fdaa::8","service_name":null,"network":{"name":"worker","org_slug":"owner"}},
			{"ip":"fdaa::9","service_name":null,"network":{"name":"worker","org_slug":"owner"}},
			{"ip":"fdaa::a","service_name":null,"network":{"name":"unknown"}},
			{"ip":"fdaa::b","service_name":null}
		]}`)
	}))
	t.Cleanup(server.Close)
	var lookups int
	ctx, stderr := warningContext(t, &mock.FlapsClient{
		NewRequestFunc: func(ctx context.Context, method, path string, _ any, _ map[string][]string) (*http.Request, error) {
			lookups++
			require.Equal(t, http.MethodGet, method)
			require.Equal(t, "/apps/source/ip_assignments", path)
			return http.NewRequestWithContext(ctx, method, server.URL+path, nil)
		},
	})
	got, err := extraFlycastNetworks(ctx, source, org)
	require.NoError(t, err)
	require.Equal(t, flypg.FlycastNetworks{OrgSlug: "owner", Names: []string{"", "worker"}}, got)
	require.Contains(t, stderr(), "unknown network")
	source.Network = "default"
	// The same owner is available on the source app when the organization
	// lookup supplies only the personal alias.
	org.RawSlug = ""
	source.Organization.Slug = "owner"
	got, err = extraFlycastNetworks(ctx, source, org)
	require.NoError(t, err)
	require.Equal(t, flypg.FlycastNetworks{OrgSlug: "owner", Names: []string{"pgnet", "worker"}}, got)
	// A network with the same name in the destination organization is unrelated.
	for _, id := range []uint64{8, 0} {
		got, err = extraFlycastNetworks(ctx, source, &uiex.Organization{InternalNumericID: id})
		require.NoError(t, err)
		require.Empty(t, got)
	}
	require.Equal(t, 2, lookups)
}

func TestExtraFlycastNetworksLookupFailure(t *testing.T) {
	stop := errors.New("list failed")
	ctx, _ := warningContext(t, &mock.FlapsClient{
		NewRequestFunc: func(context.Context, string, string, any, map[string][]string) (*http.Request, error) {
			return nil, stop
		},
	})
	source := &flaps.App{Name: "source", Organization: flaps.AppOrganizationInfo{InternalNumericID: 7}}
	_, err := extraFlycastNetworks(ctx, source, &uiex.Organization{InternalNumericID: 7})
	require.ErrorIs(t, err, stop)
	require.ErrorContains(t, err, "source")
}

func TestExtraFlycastNetworksEmptyList(t *testing.T) {
	for _, body := range []string{`{"ips":[]}`, `{"ips":null}`, `{}`, `null`} {
		t.Run(body, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, body)
			}))
			t.Cleanup(server.Close)
			ctx, _ := warningContext(t, &mock.FlapsClient{
				NewRequestFunc: func(ctx context.Context, method, path string, _ any, _ map[string][]string) (*http.Request, error) {
					return http.NewRequestWithContext(ctx, method, server.URL+path, nil)
				},
			})
			source := &flaps.App{Name: "source", Organization: flaps.AppOrganizationInfo{InternalNumericID: 7, Slug: "owner"}}
			got, err := extraFlycastNetworks(ctx, source, &uiex.Organization{InternalNumericID: 7})
			if body == `{"ips":[]}` {
				require.NoError(t, err)
				require.Empty(t, got.Names)
			} else {
				require.ErrorContains(t, err, "missing IP assignments")
			}
		})
	}
}
