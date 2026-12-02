package services

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestListShowsPortRanges(t *testing.T) {
	machine := &fly.Machine{ID: "machine", Region: "ord", State: "started", Config: &fly.MachineConfig{
		Services: []fly.MachineService{{
			Protocol:     "tcp",
			InternalPort: 8080,
			Ports: []fly.MachinePort{
				{Port: new(443), Handlers: []string{"tls", "http"}, ForceHTTPS: true},
				{StartPort: new(9000), EndPort: new(9100), Handlers: []string{"tls"}},
				{StartPort: new(10000)},
				{EndPort: new(20)},
				{},
			},
		}},
	}}
	client := &mock.FlapsClient{
		ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
			return []*fly.Machine{machine}, nil
		},
	}
	ctx, out := listContext(t, client, false)

	require.NoError(t, runList(ctx))
	for _, want := range []string{
		`443 => 8080\s.*\[TLS,HTTP\].*True`,
		`9000-9100 => 8080\s.*\[TLS\].*False`,
		`10000- => 8080\s.*\[\].*False`,
		`-20 => 8080\s.*\[\].*False`,
		`TCP\s.*- => 8080\s.*\[\].*False`,
	} {
		require.Regexp(t, want, out.String())
	}
}

func listContext(t *testing.T, client *mock.FlapsClient, jsonOutput bool) (context.Context, *bytes.Buffer) {
	t.Helper()

	io, _, out, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), io)
	ctx = flag.NewContext(ctx, pflag.NewFlagSet("test", pflag.ContinueOnError))
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: jsonOutput})
	ctx = appconfig.WithName(ctx, "test-app")
	ctx = flapsutil.NewContextWithClient(ctx, client)

	return ctx, out
}

func TestListJSON(t *testing.T) {
	service := fly.MachineService{
		Protocol:     "tcp",
		InternalPort: 8080,
		Ports: []fly.MachinePort{
			{Port: new(443), Handlers: []string{"tls", "http"}},
			{Port: new(80), Handlers: []string{"http"}, ForceHTTPS: true},
		},
	}
	machines := []*fly.Machine{
		{ID: "m1", Region: "ord", State: "started", Config: &fly.MachineConfig{Services: []fly.MachineService{service}, Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "app"}}},
		{ID: "m2", Region: "ams", State: "started", Config: &fly.MachineConfig{Services: []fly.MachineService{service}, Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "app"}}},
	}
	client := &mock.FlapsClient{
		ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
			return machines, nil
		},
	}
	ctx, out := listContext(t, client, true)

	require.NoError(t, runList(ctx))

	var got []listedService
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))
	require.Equal(t, []listedService{
		{Protocol: "tcp", Port: "80", InternalPort: 8080, Handlers: []string{"http"}, ForceHTTPS: true, ProcessGroups: []string{"app"}, Regions: []string{"ord", "ams"}, Machines: 2},
		{Protocol: "tcp", Port: "443", InternalPort: 8080, Handlers: []string{"tls", "http"}, ProcessGroups: []string{"app"}, Regions: []string{"ord", "ams"}, Machines: 2},
	}, got)
}

func TestListJSONNoMachines(t *testing.T) {
	client := &mock.FlapsClient{
		ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
			return nil, nil
		},
	}
	ctx, out := listContext(t, client, true)

	require.NoError(t, runList(ctx))
	require.JSONEq(t, "[]", out.String())
}

func TestListMergesHandlerCase(t *testing.T) {
	withHandlers := func(id string, handlers ...string) *fly.Machine {
		return &fly.Machine{ID: id, Region: "ord", State: "started", Config: &fly.MachineConfig{Services: []fly.MachineService{{
			Protocol: "tcp", InternalPort: 8080,
			Ports: []fly.MachinePort{{Port: new(80), Handlers: handlers}},
		}}}}
	}
	client := &mock.FlapsClient{
		ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
			return []*fly.Machine{withHandlers("m1", "http"), withHandlers("m2", "HTTP")}, nil
		},
	}
	ctx, out := listContext(t, client, true)

	require.NoError(t, runList(ctx))

	var got []listedService
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))
	require.Len(t, got, 1)
	require.Equal(t, 2, got[0].Machines)
}
