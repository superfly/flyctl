package ssh

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/tracing"
)

type lookupRecorder struct {
	host, network string
	err           error
	attempts      int
}

func (r *lookupRecorder) WaitForDNS(_ context.Context, _ agent.Dialer, _, host, network string) error {
	r.attempts++
	r.host, r.network = host, network
	return r.err
}

func TestConsoleHostnameWorkflowCodes(t *testing.T) {
	for _, tc := range []struct {
		name, address string
		err           error
		code          tracing.WorkflowErrorCode
		attempts      int
	}{
		{name: "invalid address", address: "http://example.internal", code: tracing.WorkflowErrorSSHAddressInvalid},
		{name: "invalid flagged address", address: "--address=http://example.internal", code: tracing.WorkflowErrorSSHAddressInvalid},
		{name: "host not found", address: "missing.internal", err: agent.ErrNoSuchHost, code: tracing.WorkflowErrorSSHDNS, attempts: 1},
		{name: "DNS transport", address: "example.internal", err: errors.New("network is unreachable"), code: tracing.WorkflowErrorSSHDNS, attempts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _ := sshFlagContext(t, tc.address)
			ctx = flapsutil.NewContextWithClient(ctx, workflowSelectionClient{machines: []*fly.Machine{{ID: "m", State: "started", Config: &fly.MachineConfig{}}}})
			lookup := &lookupRecorder{err: tc.err}
			_, _, err := lookupAddressAndContainer(ctx, lookup, nil, &flaps.App{Name: "test"}, true)
			require.Error(t, err)
			require.Equal(t, tc.code, tracing.WorkflowErrorCodeFor(err))
			require.Equal(t, tc.attempts, lookup.attempts)
		})
	}
}

func TestConsoleHostnameUsesAppNetwork(t *testing.T) {
	for _, tc := range []struct{ appNetwork, wantNetwork string }{
		{"blue", "blue"},
		{"default", ""},
	} {
		t.Run(tc.appNetwork, func(t *testing.T) {
			ctx, _ := sshFlagContext(t, "example.internal")
			ctx = flapsutil.NewContextWithClient(ctx, workflowSelectionClient{machines: []*fly.Machine{{ID: "m", State: "started", Config: &fly.MachineConfig{}}}})
			lookup := new(lookupRecorder)
			addr, _, err := lookupAddressAndContainer(ctx, lookup, nil, &flaps.App{Name: "test", Network: tc.appNetwork}, true)
			require.NoError(t, err)
			require.Equal(t, "example.internal", addr)
			require.Equal(t, addr, lookup.host)
			require.Equal(t, tc.wantNetwork, lookup.network)
		})
	}
}
