package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
)

func TestExtraFlycastNetworks(t *testing.T) {
	source := &flaps.App{Name: "source", Network: "pgnet", Organization: flaps.AppOrganizationInfo{InternalNumericID: 7, Slug: "personal"}}
	org := &uiex.Organization{InternalNumericID: 7, Slug: "personal", RawSlug: "owner"}
	on := func(network string) flaps.IPAssignment {
		ip := flycastOn(network)
		ip.Network.OrgSlug = org.RawSlug
		return ip
	}
	other := on("apps")
	other.Network.OrgSlug = "other"
	scoped := on("service")
	scoped.ServiceName = "specific"
	egress := on("egress")
	egress.Egress = true
	public := on("public")
	public.IP = "2a09:8280::1"
	assignments := &flaps.ListIPAssignmentsResponse{IPs: []flaps.IPAssignment{
		on("pgnet"), on(""), other, scoped, egress, public,
		on("worker"), on("worker"), on(""), flycastOn("unknown"), {IP: "fdaa:0:1::4"},
	}}
	var lookups []string
	ctx, stderr := warningContext(t, &mock.FlapsClient{
		GetIPAssignmentsFunc: func(_ context.Context, name string) (*flaps.ListIPAssignmentsResponse, error) {
			lookups = append(lookups, name)
			return assignments, nil
		},
	})
	got, err := extraFlycastNetworks(ctx, source, org)
	require.NoError(t, err)
	require.Equal(t, []string{"", "worker"}, got)
	require.Contains(t, stderr(), "unknown network")
	source.Network = "default"
	got, err = extraFlycastNetworks(ctx, source, org)
	require.NoError(t, err)
	require.Equal(t, []string{"pgnet", "worker"}, got)
	// A network with the same name in the destination organization is unrelated.
	for _, id := range []uint64{8, 0} {
		got, err = extraFlycastNetworks(ctx, source, &uiex.Organization{InternalNumericID: id})
		require.NoError(t, err)
		require.Empty(t, got)
	}
	require.Equal(t, []string{"source", "source"}, lookups)
}

func TestExtraFlycastNetworksLookupFailure(t *testing.T) {
	stop := errors.New("list failed")
	ctx, _ := warningContext(t, &mock.FlapsClient{
		GetIPAssignmentsFunc: func(context.Context, string) (*flaps.ListIPAssignmentsResponse, error) { return nil, stop },
	})
	source := &flaps.App{Name: "source", Organization: flaps.AppOrganizationInfo{InternalNumericID: 7}}
	_, err := extraFlycastNetworks(ctx, source, &uiex.Organization{InternalNumericID: 7})
	require.ErrorIs(t, err, stop)
	require.ErrorContains(t, err, "source")
}
